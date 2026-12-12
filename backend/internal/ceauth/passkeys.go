//go:build community

package ceauth

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/google/uuid"
)

// Passkeys (WebAuthn, github.com/go-webauthn/webauthn, BSD-3-Clause): a person adds them in their account settings
// and signs in with one instead of a password and a code. The calls and their shapes are Ciphera ID's (register
// begin and finish, sign-in begin and finish, list, rename, remove), without the vault key a Cloud passkey wraps:
// the Community Edition has no vault.
//
// 🔴 A PASSKEY SIGNS IN WITH NO SECOND FACTOR, so it must prove the person: user verification (a fingerprint, a face
// or the device's PIN) is required when it is made and every time it signs in. A security key with no PIN cannot be
// added. Adding and removing one asks for the password again first (purposes "pky" and "pkr", reauth.go), so a
// stolen session cannot leave a passkey of its own behind.

const (
	// maxPasskeys is how many passkeys one person may keep (a laptop, a phone, a security key, and spares).
	maxPasskeys = 10
	// ceremonyTTL is how long a passkey prompt may stay open between its two calls.
	ceremonyTTL = 5 * time.Minute
	// passkeyNameMax bounds a passkey's name, in characters.
	passkeyNameMax = 64
	// beginsPerAddress bounds how many passkey sign-ins one network address may start within failWindow: each one
	// keeps a little state for ceremonyTTL.
	beginsPerAddress = 60
)

// waUser is a person as the WebAuthn library sees them: the user handle is their account id, which a discoverable
// sign-in hands back to find them.
type waUser struct {
	u     *User
	creds []webauthn.Credential
}

func (w *waUser) WebAuthnID() []byte                         { return []byte(w.u.ID) }
func (w *waUser) WebAuthnName() string                       { return w.u.Email }
func (w *waUser) WebAuthnDisplayName() string                { return displayNameOf(w.u) }
func (w *waUser) WebAuthnCredentials() []webauthn.Credential { return w.creds }

func displayNameOf(u *User) string {
	if strings.TrimSpace(u.DisplayName) != "" {
		return u.DisplayName
	}
	return u.Email
}

// newRelyingParty is this server as a WebAuthn relying party: its id is PUBLIC_URL's host, the only origin it
// accepts is PUBLIC_URL's. It answers nil, nil when PUBLIC_URL has no host (tests that never use passkeys).
func newRelyingParty(publicURL string) (*webauthn.WebAuthn, error) {
	u, err := url.Parse(publicURL)
	if err != nil || u.Hostname() == "" {
		return nil, nil
	}
	return webauthn.New(&webauthn.Config{
		RPID:          u.Hostname(),
		RPDisplayName: "Pulse",
		RPOrigins:     []string{u.Scheme + "://" + u.Host},
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			// * Required, not preferred: a sign-in with a passkey names no account first (a discoverable sign-in),
			// * which only a passkey the authenticator keeps can answer.
			ResidentKey:        protocol.ResidentKeyRequirementRequired,
			RequireResidentKey: protocol.ResidentKeyRequired(),
			UserVerification:   protocol.VerificationRequired,
		},
	})
}

// --- the database ---

type passkeyRow struct {
	ID         []byte
	Name       string
	CreatedAt  time.Time
	LastUsedAt sql.NullTime
	Credential webauthn.Credential
}

func (s *store) passkeys(ctx context.Context, userID string) ([]passkeyRow, error) {
	rows, err := s.db().QueryContext(ctx, `SELECT credential_id, name, created_at, last_used_at, credential
		FROM user_passkeys WHERE user_id = $1 ORDER BY created_at`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []passkeyRow
	for rows.Next() {
		var r passkeyRow
		var raw []byte
		if err := rows.Scan(&r.ID, &r.Name, &r.CreatedAt, &r.LastUsedAt, &raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &r.Credential); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

var errPasskeyLimit = errors.New("ceauth: this account has the most passkeys it may keep")

// addPasskey stores a new passkey, holding the person's row while it counts, so two at once cannot pass the limit.
func (s *store) addPasskey(ctx context.Context, userID, name string, cred *webauthn.Credential) error {
	raw, err := json.Marshal(cred)
	if err != nil {
		return err
	}
	tx, err := s.db().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT 1 FROM users WHERE id = $1 FOR UPDATE`, userID); err != nil {
		return err
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM user_passkeys WHERE user_id = $1`, userID).Scan(&n); err != nil {
		return err
	}
	if n >= maxPasskeys {
		return errPasskeyLimit
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO user_passkeys (user_id, credential_id, credential, name)
		VALUES ($1, $2, $3, $4)`, userID, cred.ID, raw, name); err != nil {
		return err
	}
	return tx.Commit()
}

// passkeyUsed stores what a sign-in changed (the signature counter and the backup state) and when it was used.
func (s *store) passkeyUsed(ctx context.Context, userID string, cred *webauthn.Credential) error {
	raw, err := json.Marshal(cred)
	if err != nil {
		return err
	}
	_, err = s.db().ExecContext(ctx, `UPDATE user_passkeys SET credential = $3, last_used_at = NOW()
		WHERE user_id = $1 AND credential_id = $2`, userID, cred.ID, raw)
	return err
}

func (s *store) renamePasskey(ctx context.Context, userID string, credID []byte, name string) (bool, error) {
	res, err := s.db().ExecContext(ctx, `UPDATE user_passkeys SET name = $3 WHERE user_id = $1 AND credential_id = $2`,
		userID, credID, name)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// removePasskey deletes one of the person's passkeys and answers its name, and false when there was none.
func (s *store) removePasskey(ctx context.Context, userID string, credID []byte) (string, bool, error) {
	var name string
	err := s.db().QueryRowContext(ctx, `DELETE FROM user_passkeys WHERE user_id = $1 AND credential_id = $2 RETURNING name`,
		userID, credID).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return name, err == nil, err
}

// --- the ceremony's state between its two calls ---

func (s *Service) keepCeremony(ctx context.Context, sd *webauthn.SessionData) (string, error) {
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return "", err
	}
	raw, err := json.Marshal(sd)
	if err != nil {
		return "", err
	}
	key := hex.EncodeToString(id)
	return key, s.oneShot.put(ctx, "ceauth:webauthn:"+key, raw, ceremonyTTL)
}

func (s *Service) takeCeremony(ctx context.Context, key string) (*webauthn.SessionData, bool) {
	if key == "" || len(key) > 64 {
		return nil, false
	}
	raw, ok, err := s.oneShot.take(ctx, "ceauth:webauthn:"+key)
	if err != nil {
		slog.Error("ceauth: read passkey prompt", "error", err)
		return nil, false
	}
	if !ok {
		return nil, false
	}
	var sd webauthn.SessionData
	if err := json.Unmarshal(raw, &sd); err != nil {
		return nil, false
	}
	return &sd, true
}

// --- the calls ---

func (s *Service) passkeysReady(c *gin.Context) bool {
	if s.rp == nil {
		fail(c, http.StatusServiceUnavailable, "passkeys_unavailable", "Passkeys need the server's PUBLIC_URL.")
		return false
	}
	return true
}

func (s *Service) userWithPasskeys(ctx context.Context, u *User) (*waUser, []passkeyRow, error) {
	rows, err := s.store.passkeys(ctx, u.ID)
	if err != nil {
		return nil, nil, err
	}
	w := &waUser{u: u}
	for _, r := range rows {
		w.creds = append(w.creds, r.Credential)
	}
	return w, rows, nil
}

// registerBegin opens the prompt that makes a passkey for the signed-in person.
func (s *Service) registerBegin(c *gin.Context) {
	if !s.passkeysReady(c) {
		return
	}
	u, ok := s.signedInUser(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	w, rows, err := s.userWithPasskeys(ctx, u)
	if err != nil {
		slog.Error("ceauth: list passkeys", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	if len(rows) >= maxPasskeys {
		fail(c, http.StatusConflict, "passkey_limit", "This account has the most passkeys it can keep. Remove one first.")
		return
	}
	// * The passkeys the person has are excluded, so the same authenticator is not added twice.
	creation, sd, err := s.rp.BeginRegistration(w, webauthn.WithExclusions(webauthn.Credentials(w.creds).CredentialDescriptors()))
	if err != nil {
		slog.Error("ceauth: begin passkey", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	key, err := s.keepCeremony(ctx, sd)
	if err != nil {
		slog.Error("ceauth: keep passkey prompt", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	c.JSON(http.StatusOK, gin.H{"sessionId": key, "creationOptions": creation})
}

type registerFinishRequest struct {
	SessionID   string          `json:"sessionId"`
	Response    json.RawMessage `json:"response"`
	ReauthToken string          `json:"reauth_token"`
	DisplayName string          `json:"display_name"`
}

// registerFinish checks the authenticator's answer and keeps the passkey.
func (s *Service) registerFinish(c *gin.Context) {
	if !s.passkeysReady(c) {
		return
	}
	u, ok := s.signedInUser(c)
	if !ok {
		return
	}
	var req registerFinishRequest
	if err := c.ShouldBindJSON(&req); err != nil || req.SessionID == "" || len(req.Response) == 0 {
		fail(c, http.StatusBadRequest, "bad_request", "The request could not be read.")
		return
	}
	name, err := passkeyName(req.DisplayName)
	if err != nil {
		fail(c, http.StatusBadRequest, "bad_name", err.Error())
		return
	}
	if err := s.spendReauth(c, u.ID, purposeAddPasskey, req.ReauthToken); err != nil {
		reauthRequired(c)
		return
	}
	ctx := c.Request.Context()
	sd, ok := s.takeCeremony(ctx, req.SessionID)
	if !ok {
		fail(c, http.StatusBadRequest, "prompt_expired", "The passkey prompt expired. Try again.")
		return
	}
	parsed, err := protocol.ParseCredentialCreationResponseBytes(req.Response)
	if err != nil {
		fail(c, http.StatusBadRequest, "passkey_refused", "The passkey could not be added. Try again.")
		return
	}
	w, _, err := s.userWithPasskeys(ctx, u)
	if err != nil {
		slog.Error("ceauth: list passkeys", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	cred, err := s.rp.CreateCredential(w, *sd, parsed)
	if err != nil {
		slog.Info("ceauth: passkey refused at enrolment", "error", err)
		fail(c, http.StatusBadRequest, "passkey_refused", "The passkey could not be added. Try again.")
		return
	}
	if !cred.Flags.UserVerified {
		// * The library refuses this already, as the prompt required verification; kept as the rule itself.
		fail(c, http.StatusBadRequest, "passkey_unverified", "This passkey cannot confirm it is you. Use one with a fingerprint, face or PIN.")
		return
	}
	if err := s.store.addPasskey(ctx, u.ID, name, cred); err != nil {
		if errors.Is(err, errPasskeyLimit) {
			fail(c, http.StatusConflict, "passkey_limit", "This account has the most passkeys it can keep. Remove one first.")
			return
		}
		slog.Error("ceauth: store passkey", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	s.sendAccountEmail(ctx, u, "id_passkey_added", u.TwoFactorAlerts,
		map[string]any{"passkey_name": name, "timestamp": alertTime(s.now(), "")})
	c.JSON(http.StatusOK, gin.H{"message": "Passkey added", "credential": passkeyInfo{
		ID: base64.RawURLEncoding.EncodeToString(cred.ID), CreatedAt: s.now(), DisplayName: name}})
}

// passkeyName is the name a person gave a passkey, or "Passkey".
func passkeyName(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "Passkey", nil
	}
	if utf8.RuneCountInString(s) > passkeyNameMax {
		return "", errors.New("Use a name of " + strconv.Itoa(passkeyNameMax) + " characters at most.")
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return "", errors.New("The name has a character that cannot be shown.")
		}
	}
	return s, nil
}

// loginBegin opens a sign-in prompt for any passkey of this server (a discoverable sign-in: no address first).
func (s *Service) loginBegin(c *gin.Context) {
	if !s.passkeysReady(c) {
		return
	}
	ctx := c.Request.Context()
	if !s.limiter.allow(ctx, "passkey-begin", clientAddress(c), beginsPerAddress) {
		fail(c, http.StatusTooManyRequests, "too_many_attempts", "Too many attempts. Try again in a few minutes.")
		return
	}
	assertion, sd, err := s.rp.BeginDiscoverableLogin(webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		slog.Error("ceauth: begin passkey sign-in", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	key, err := s.keepCeremony(ctx, sd)
	if err != nil {
		slog.Error("ceauth: keep passkey prompt", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	c.JSON(http.StatusOK, gin.H{"sessionId": key, "assertionOptions": assertion})
}

type loginFinishRequest struct {
	SessionID string          `json:"sessionId"`
	Response  json.RawMessage `json:"response"`
}

// passkeyRefused is the one answer a refused passkey sign-in gets.
func passkeyRefused(c *gin.Context) {
	fail(c, http.StatusUnauthorized, "passkey_refused", "This passkey was not accepted.")
}

// loginFinish checks the passkey's signature and opens a session for its person. A passkey proved the person
// (user verification is required), so no two-step code is asked.
func (s *Service) loginFinish(c *gin.Context) {
	if !s.passkeysReady(c) {
		return
	}
	ctx := c.Request.Context()
	ip := clientAddress(c)
	if blocked, wait := s.limiter.blockedAddress(ctx, ip); blocked {
		c.Header("Retry-After", strconv.Itoa(int(wait.Round(time.Second).Seconds())))
		fail(c, http.StatusTooManyRequests, "too_many_attempts", "Too many attempts. Try again in a few minutes.")
		return
	}
	var req loginFinishRequest
	if err := c.ShouldBindJSON(&req); err != nil || req.SessionID == "" || len(req.Response) == 0 {
		fail(c, http.StatusBadRequest, "bad_request", "The request could not be read.")
		return
	}
	sd, ok := s.takeCeremony(ctx, req.SessionID)
	if !ok {
		fail(c, http.StatusBadRequest, "prompt_expired", "The passkey prompt expired. Try again.")
		return
	}
	parsed, err := protocol.ParseCredentialRequestResponseBytes(req.Response)
	if err != nil {
		s.limiter.failAddress(ctx, ip)
		passkeyRefused(c)
		return
	}
	var found *User
	user, cred, err := s.rp.ValidatePasskeyLogin(func(_, userHandle []byte) (webauthn.User, error) {
		// * The handle is an account id this server gave the passkey; anything else is refused before a query.
		if _, err := uuid.Parse(string(userHandle)); err != nil {
			return nil, errors.New("not an account handle of this server")
		}
		u, err := s.store.userByID(ctx, string(userHandle))
		if err != nil {
			return nil, err
		}
		if u == nil {
			return nil, errors.New("no such account")
		}
		w, _, err := s.userWithPasskeys(ctx, u)
		if err != nil {
			return nil, err
		}
		found = u
		return w, nil
	}, *sd, parsed)
	if err != nil || user == nil || found == nil {
		slog.Info("ceauth: passkey sign-in refused", "error", err)
		s.limiter.failAddress(ctx, ip)
		passkeyRefused(c)
		return
	}
	if !cred.Flags.UserVerified {
		s.limiter.failAddress(ctx, ip)
		passkeyRefused(c)
		return
	}
	if cred.Authenticator.CloneWarning {
		// * The authenticator's counter went backwards: two copies of one key exist. Refused, and logged.
		slog.Warn("ceauth: a passkey's signature counter went backwards; sign-in refused", "user_id", found.ID)
		s.limiter.failAddress(ctx, ip)
		passkeyRefused(c)
		return
	}
	if found.DisabledAt.Valid {
		fail(c, http.StatusForbidden, "account_disabled", "This account is turned off. Ask the server's admin.")
		return
	}
	if err := s.store.passkeyUsed(ctx, found.ID, cred); err != nil {
		slog.Warn("ceauth: record passkey use", "error", err)
	}
	s.openSession(c, found, http.StatusOK, signInPasskey, "")
}

type passkeyInfo struct {
	ID          string     `json:"id"`
	CreatedAt   time.Time  `json:"created_at"`
	LastUsedAt  *time.Time `json:"last_used_at"`
	DisplayName string     `json:"display_name"`
	PRFEnabled  bool       `json:"prf_enabled"`
}

// listPasskeys answers the signed-in person's passkeys, oldest first.
func (s *Service) listPasskeys(c *gin.Context) {
	u, ok := s.signedInUser(c)
	if !ok {
		return
	}
	rows, err := s.store.passkeys(c.Request.Context(), u.ID)
	if err != nil {
		slog.Error("ceauth: list passkeys", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	out := make([]passkeyInfo, 0, len(rows))
	for _, r := range rows {
		info := passkeyInfo{ID: base64.RawURLEncoding.EncodeToString(r.ID), CreatedAt: r.CreatedAt, DisplayName: r.Name}
		if r.LastUsedAt.Valid {
			t := r.LastUsedAt.Time
			info.LastUsedAt = &t
		}
		out = append(out, info)
	}
	c.JSON(http.StatusOK, gin.H{"credentials": out})
}

func credentialIDParam(c *gin.Context) ([]byte, bool) {
	id, err := base64.RawURLEncoding.DecodeString(c.Param("id"))
	if err != nil || len(id) == 0 || len(id) > 1023 {
		fail(c, http.StatusNotFound, "not_found", "No such passkey.")
		return nil, false
	}
	return id, true
}

type renamePasskeyRequest struct {
	DisplayName string `json:"display_name"`
}

func (s *Service) renamePasskey(c *gin.Context) {
	u, ok := s.signedInUser(c)
	if !ok {
		return
	}
	id, ok := credentialIDParam(c)
	if !ok {
		return
	}
	var req renamePasskeyRequest
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.DisplayName) == "" {
		fail(c, http.StatusBadRequest, "bad_name", "Give the passkey a name.")
		return
	}
	name, err := passkeyName(req.DisplayName)
	if err != nil {
		fail(c, http.StatusBadRequest, "bad_name", err.Error())
		return
	}
	renamed, err := s.store.renamePasskey(c.Request.Context(), u.ID, id, name)
	if err != nil {
		slog.Error("ceauth: rename passkey", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	if !renamed {
		fail(c, http.StatusNotFound, "not_found", "No such passkey.")
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "Passkey renamed"})
}

type removePasskeyRequest struct {
	ReauthToken string `json:"reauth_token"`
}

func (s *Service) removePasskey(c *gin.Context) {
	u, ok := s.signedInUser(c)
	if !ok {
		return
	}
	id, ok := credentialIDParam(c)
	if !ok {
		return
	}
	var req removePasskeyRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		reauthRequired(c)
		return
	}
	if err := s.spendReauth(c, u.ID, purposeRemovePasskey, req.ReauthToken); err != nil {
		reauthRequired(c)
		return
	}
	name, removed, err := s.store.removePasskey(c.Request.Context(), u.ID, id)
	if err != nil {
		slog.Error("ceauth: remove passkey", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	if !removed {
		fail(c, http.StatusNotFound, "not_found", "No such passkey.")
		return
	}
	s.sendAccountEmail(c.Request.Context(), u, "id_passkey_removed", u.TwoFactorAlerts,
		map[string]any{"passkey_name": name, "timestamp": alertTime(s.now(), "")})
	c.JSON(http.StatusOK, gin.H{"message": "Passkey removed"})
}
