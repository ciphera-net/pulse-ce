//go:build community

package ceauth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/encryption"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
)

// Two-step codes: set up, confirmed, used at sign-in, turned off; and the recovery codes that stand in for a lost
// authenticator. The request and response shapes are Ciphera ID's (the dashboard's lib/api/2fa.ts), so the account
// settings render unchanged.

const (
	// challengeTTL is how long a sign-in may wait between its password and its code.
	challengeTTL = 5 * time.Minute
	// challengeAudience keeps the half-way token of a two-step sign-in from being used as a session anywhere.
	challengeAudience = "ciphera:pulse:ce-two-step"
)

// --- the database ---

type totpState struct {
	secretEnc []byte
	enabled   bool
	lastStep  int64
}

func (s *store) totp(ctx context.Context, userID string) (*totpState, error) {
	st := &totpState{}
	var enabledAt sql.NullTime
	err := s.db().QueryRowContext(ctx, `SELECT secret_encrypted, enabled_at, last_used_step FROM user_totp WHERE user_id = $1`,
		userID).Scan(&st.secretEnc, &enabledAt, &st.lastStep)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	st.enabled = enabledAt.Valid
	return st, nil
}

// putPendingTOTP keeps a new secret awaiting its first code; it never replaces one that is on.
func (s *store) putPendingTOTP(ctx context.Context, userID string, secretEnc []byte) error {
	res, err := s.db().ExecContext(ctx, `
		INSERT INTO user_totp (user_id, secret_encrypted) VALUES ($1, $2)
		ON CONFLICT (user_id) DO UPDATE
		   SET secret_encrypted = EXCLUDED.secret_encrypted, last_used_step = 0, created_at = NOW()
		 WHERE user_totp.enabled_at IS NULL`, userID, secretEnc)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errTOTPAlreadyOn
	}
	return nil
}

var errTOTPAlreadyOn = errors.New("ceauth: two-step codes are already on")

// enableTOTP turns the pending secret on, at the step its first code matched, with a fresh set of recovery codes.
func (s *store) enableTOTP(ctx context.Context, userID string, step int64, codeHashes [][]byte) error {
	tx, err := s.db().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after Commit
	res, err := tx.ExecContext(ctx, `UPDATE user_totp SET enabled_at = NOW(), last_used_step = $2
		WHERE user_id = $1 AND enabled_at IS NULL`, userID, step)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errTOTPAlreadyOn
	}
	if err := replaceRecoveryCodesTx(ctx, tx, userID, codeHashes); err != nil {
		return err
	}
	return tx.Commit()
}

func replaceRecoveryCodesTx(ctx context.Context, tx *sql.Tx, userID string, codeHashes [][]byte) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM user_recovery_codes WHERE user_id = $1`, userID); err != nil {
		return err
	}
	for _, h := range codeHashes {
		if _, err := tx.ExecContext(ctx, `INSERT INTO user_recovery_codes (user_id, code_hash) VALUES ($1, $2)`,
			userID, h); err != nil {
			return err
		}
	}
	return nil
}

func (s *store) replaceRecoveryCodes(ctx context.Context, userID string, codeHashes [][]byte) error {
	tx, err := s.db().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after Commit
	if err := replaceRecoveryCodesTx(ctx, tx, userID, codeHashes); err != nil {
		return err
	}
	return tx.Commit()
}

// useTOTPStep records the step a code matched; false when that step, or a later one, was already used (two requests
// with one code race here and only one wins).
func (s *store) useTOTPStep(ctx context.Context, userID string, step int64) (bool, error) {
	res, err := s.db().ExecContext(ctx, `UPDATE user_totp SET last_used_step = $2
		WHERE user_id = $1 AND enabled_at IS NOT NULL AND last_used_step < $2`, userID, step)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// useRecoveryCode spends one unused recovery code; false when none matches.
func (s *store) useRecoveryCode(ctx context.Context, userID string, hash []byte) (bool, error) {
	res, err := s.db().ExecContext(ctx, `
		UPDATE user_recovery_codes SET used_at = NOW()
		 WHERE id = (SELECT id FROM user_recovery_codes
		              WHERE user_id = $1 AND code_hash = $2 AND used_at IS NULL LIMIT 1 FOR UPDATE)`, userID, hash)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

func (s *store) disableTOTP(ctx context.Context, userID string) error {
	tx, err := s.db().BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after Commit
	for _, q := range []string{`DELETE FROM user_recovery_codes WHERE user_id = $1`, `DELETE FROM user_totp WHERE user_id = $1`} {
		if _, err := tx.ExecContext(ctx, q, userID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// --- the half-way token of a two-step sign-in ---

func (s *Service) mintChallenge(userID string, now time.Time) (string, error) {
	return jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{
		Issuer:    s.issuer,
		Subject:   userID,
		Audience:  jwt.ClaimStrings{challengeAudience},
		IssuedAt:  jwt.NewNumericDate(now),
		ExpiresAt: jwt.NewNumericDate(now.Add(challengeTTL)),
	}).SignedString(s.secret)
}

func (s *Service) challengeUser(token string) (string, error) {
	claims := &jwt.RegisteredClaims{}
	parsed, err := jwt.ParseWithClaims(token, claims, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method %v", t.Header["alg"])
		}
		return s.secret, nil
	}, jwt.WithAudience(challengeAudience), jwt.WithExpirationRequired())
	if err != nil || !parsed.Valid || claims.Subject == "" {
		return "", errors.New("ceauth: the sign-in step has expired")
	}
	return claims.Subject, nil
}

// --- the secret, sealed ---

func (s *Service) seal(secret string) ([]byte, error) {
	return encryption.Encrypt([]byte(secret), s.encKey)
}

func (s *Service) unseal(enc []byte) (string, error) {
	b, err := encryption.Decrypt(enc, s.encKey)
	return string(b), err
}

// --- the calls ---

type secondFactor struct {
	ChallengeToken string `json:"challenge_token"`
	Code           string `json:"code"`
	TOTPCode       string `json:"totp_code"`
	RecoveryCode   string `json:"recovery_code"`
	// Timezone is the browser's (an IANA name), for the times the account emails print; optional.
	Timezone string `json:"timezone"`
}

func (f secondFactor) totp() string {
	if f.Code != "" {
		return f.Code
	}
	return f.TOTPCode
}

// checkSecondFactor spends a two-step code or a recovery code of u's. A refusal answers false and no error.
func (s *Service) checkSecondFactor(ctx context.Context, u *User, f secondFactor) (bool, error) {
	if code := strings.TrimSpace(f.totp()); code != "" {
		st, err := s.store.totp(ctx, u.ID)
		if err != nil || st == nil || !st.enabled {
			return false, err
		}
		secret, err := s.unseal(st.secretEnc)
		if err != nil {
			return false, fmt.Errorf("ceauth: unseal the two-step secret: %w", err)
		}
		step, ok := checkTOTP(secret, code, s.now(), st.lastStep)
		if !ok {
			return false, nil
		}
		return s.store.useTOTPStep(ctx, u.ID, step)
	}
	if rc := strings.TrimSpace(f.RecoveryCode); rc != "" {
		return s.store.useRecoveryCode(ctx, u.ID, hashRecoveryCode(rc))
	}
	return false, nil
}

// loginSecondStep finishes a sign-in that needs a two-step code: the half-way token from login, then a code or a
// recovery code.
func (s *Service) loginSecondStep(c *gin.Context) {
	var req secondFactor
	if err := c.ShouldBindJSON(&req); err != nil {
		fail(c, http.StatusBadRequest, "bad_request", "The request could not be read.")
		return
	}
	userID, err := s.challengeUser(req.ChallengeToken)
	if err != nil {
		fail(c, http.StatusUnauthorized, "challenge_expired", "This sign-in took too long. Start again with your password.")
		return
	}
	ctx := c.Request.Context()
	u, err := s.store.userByID(ctx, userID)
	if err != nil {
		slog.Error("ceauth: look up account", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	if u == nil || u.DisabledAt.Valid {
		fail(c, http.StatusUnauthorized, "challenge_expired", "This sign-in took too long. Start again with your password.")
		return
	}
	ip := clientAddress(c)
	if blocked, wait := s.limiter.blocked(ctx, u.Email, ip); blocked {
		c.Header("Retry-After", strconv.Itoa(int(wait.Round(time.Second).Seconds())))
		fail(c, http.StatusTooManyRequests, "too_many_attempts", "Too many attempts. Try again in a few minutes.")
		return
	}
	ok, err := s.checkSecondFactor(ctx, u, req)
	if err != nil {
		slog.Error("ceauth: check the second step", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	if !ok {
		s.limiter.fail(ctx, u.Email, ip)
		fail(c, http.StatusUnauthorized, "invalid_code", "That code is not right. Check your authenticator app and try again.")
		return
	}
	how := signInPassword
	if strings.TrimSpace(req.RecoveryCode) != "" {
		how = signInRecoveryCode
	}
	s.openSession(c, u, http.StatusOK, how, req.Timezone)
}

// signedInUser answers the person the API's middleware admitted, or writes the refusal itself.
func (s *Service) signedInUser(c *gin.Context) (*User, bool) {
	u, err := s.store.userByID(c.Request.Context(), c.GetString("userID"))
	if err != nil {
		slog.Error("ceauth: look up account", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return nil, false
	}
	if u == nil || u.DisabledAt.Valid {
		fail(c, http.StatusUnauthorized, "unauthorized", "Not signed in.")
		return nil, false
	}
	return u, true
}

// totpSetup makes a secret and answers it with its QR code; it stays off until a code from it is confirmed.
func (s *Service) totpSetup(c *gin.Context) {
	u, ok := s.signedInUser(c)
	if !ok {
		return
	}
	if u.TOTPEnabled {
		fail(c, http.StatusConflict, "already_on", "Two-step codes are already on.")
		return
	}
	secret, err := newTOTPSecret()
	if err != nil {
		slog.Error("ceauth: totp secret", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	enc, err := s.seal(secret)
	if err != nil {
		slog.Error("ceauth: seal the two-step secret", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	ctx := c.Request.Context()
	if err := s.store.putPendingTOTP(ctx, u.ID, enc); err != nil {
		if errors.Is(err, errTOTPAlreadyOn) {
			fail(c, http.StatusConflict, "already_on", "Two-step codes are already on.")
			return
		}
		slog.Error("ceauth: keep the two-step secret", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	qr, err := qrDataURL(otpauthURI(s.totpIssuer, u.Email, secret))
	if err != nil {
		slog.Error("ceauth: qr code", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	c.JSON(http.StatusOK, gin.H{"secret": secret, "qr_code": qr})
}

// totpVerify confirms the first code and turns two-step codes on, answering the recovery codes once.
func (s *Service) totpVerify(c *gin.Context) {
	u, ok := s.signedInUser(c)
	if !ok {
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		fail(c, http.StatusBadRequest, "bad_request", "The request could not be read.")
		return
	}
	ctx := c.Request.Context()
	st, err := s.store.totp(ctx, u.ID)
	if err != nil {
		slog.Error("ceauth: read the two-step secret", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	if st == nil || st.enabled {
		fail(c, http.StatusConflict, "nothing_to_confirm", "Start setting up two-step codes again.")
		return
	}
	secret, err := s.unseal(st.secretEnc)
	if err != nil {
		slog.Error("ceauth: unseal the two-step secret", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	step, ok := checkTOTP(secret, req.Code, s.now(), 0)
	if !ok {
		fail(c, http.StatusUnauthorized, "invalid_code", "That code is not right. Check your authenticator app and try again.")
		return
	}
	codes, hashes, err := newRecoveryCodes()
	if err != nil {
		slog.Error("ceauth: recovery codes", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	if err := s.store.enableTOTP(ctx, u.ID, step, hashes); err != nil {
		if errors.Is(err, errTOTPAlreadyOn) {
			fail(c, http.StatusConflict, "already_on", "Two-step codes are already on.")
			return
		}
		slog.Error("ceauth: turn two-step codes on", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	s.sendAccountEmail(ctx, u, "id_2fa_enabled", u.TwoFactorAlerts, map[string]any{"timestamp": alertTime(s.now(), "")})
	c.JSON(http.StatusOK, gin.H{"message": "Two-step codes are on.", "recovery_codes": codes})
}

// totpDisable turns two-step codes off after a code or a recovery code, and ends every other session.
func (s *Service) totpDisable(c *gin.Context) {
	u, ok := s.signedInUser(c)
	if !ok {
		return
	}
	var req secondFactor
	if err := c.ShouldBindJSON(&req); err != nil {
		fail(c, http.StatusBadRequest, "bad_request", "The request could not be read.")
		return
	}
	if !u.TOTPEnabled {
		fail(c, http.StatusConflict, "already_off", "Two-step codes are already off.")
		return
	}
	ctx := c.Request.Context()
	ok, err := s.checkSecondFactor(ctx, u, req)
	if err != nil {
		slog.Error("ceauth: check the second step", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	if !ok {
		fail(c, http.StatusUnauthorized, "invalid_code", "That code is not right. Check your authenticator app and try again.")
		return
	}
	if err := s.store.disableTOTP(ctx, u.ID); err != nil {
		slog.Error("ceauth: turn two-step codes off", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	s.endOtherSessions(c, u.ID, "two_step_removed")
	s.sendAccountEmail(ctx, u, "id_2fa_disabled", u.TwoFactorAlerts, map[string]any{"timestamp": alertTime(s.now(), "")})
	c.Status(http.StatusNoContent)
}

// totpRecovery replaces the recovery codes after a two-step code.
func (s *Service) totpRecovery(c *gin.Context) {
	u, ok := s.signedInUser(c)
	if !ok {
		return
	}
	var req secondFactor
	if err := c.ShouldBindJSON(&req); err != nil {
		fail(c, http.StatusBadRequest, "bad_request", "The request could not be read.")
		return
	}
	if !u.TOTPEnabled {
		fail(c, http.StatusConflict, "already_off", "Two-step codes are off.")
		return
	}
	ctx := c.Request.Context()
	ok, err := s.checkSecondFactor(ctx, u, secondFactor{TOTPCode: req.totp()})
	if err != nil {
		slog.Error("ceauth: check the second step", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	if !ok {
		fail(c, http.StatusUnauthorized, "invalid_code", "That code is not right. Check your authenticator app and try again.")
		return
	}
	codes, hashes, err := newRecoveryCodes()
	if err == nil {
		err = s.store.replaceRecoveryCodes(ctx, u.ID, hashes)
	}
	if err != nil {
		slog.Error("ceauth: replace recovery codes", "error", err)
		fail(c, http.StatusInternalServerError, "internal", "Something went wrong.")
		return
	}
	s.sendAccountEmail(ctx, u, "id_recovery_codes_regenerated", u.TwoFactorAlerts, map[string]any{"timestamp": alertTime(s.now(), "")})
	c.JSON(http.StatusOK, gin.H{"recovery_codes": codes})
}

// endOtherSessions ends every session of userID but the caller's own, and makes their access tokens stop at once.
// The caller's own access token stops too (the mark is per person), and its refresh, which still works, brings a new
// one: the dashboard does that by itself on the next 401.
func (s *Service) endOtherSessions(c *gin.Context, userID, reason string) {
	ctx := c.Request.Context()
	now := s.now()
	keep := ""
	if _, sid, err := sessionOf(s.secret, strings.TrimSpace(strings.TrimPrefix(c.GetHeader("Authorization"), "Bearer "))); err == nil {
		keep = sid
	}
	if err := s.store.endAllSessions(ctx, userID, keep, reason, now); err != nil {
		slog.Error("ceauth: end the other sessions", "error", err)
	}
	markAllEnded(ctx, s.rdb, userID, now)
}
