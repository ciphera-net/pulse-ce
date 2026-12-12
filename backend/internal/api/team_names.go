package api

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/accounts"
	"github.com/ciphera/pulse-backend/internal/apierror"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/teamnames"
)

// End-to-end encrypted team names, the server's routes (design
// an internal note §6.2 to §6.6; review
// an internal note). The server stores public keys, sealed
// private keys and sealed rows it cannot read. Who each route answers:
//
//   - The TEAM routes (GET and PUT /api/v1/organizations/:id/team-names) take the team from the PATH,
//     never the team the request is otherwise acting in, and check membership of it as the members route
//     does: a non-member gets its 404.
//   - The PERSON routes (/api/v1/me/team-key) answer any signed-in person: the team names and the team
//     emails (team_emails.go) both need the person's key.
//   - DELETE /api/v1/me/team-names asks for no membership on purpose (review N7): a person who clears
//     their name withdraws every copy, in teams they have left too.
//
// 🔑 ONLY A HOLDER OF THE PERSON'S VAULT PUBLISHES THEIR KEY (design §17). POST /me/team-key stores a person's
// first key, with no password asked. For an account with a vault-proof key at ciphera-id it does so only after
// ciphera-id has spent a single-use re-auth token of purpose tkp, which ciphera-id mints once the browser has
// signed a challenge with that proof key, and only the person's open vault unseals the proof key. An account
// with no proof key yet (no credential ceremony since ciphera-id began registering them) publishes without a
// token (R81): ciphera-id's identity read says which, asked afresh on every such request. PUT, the reset (it
// deletes every row sealed to or by the person), stores a key only after ciphera-id has spent a token the
// person minted with their password (purpose tmk). What stays open: a stolen session can still publish a first
// key for someone with neither a team key nor a proof key, until that person's next credential ceremony
// registers a proof key; teammates then seal display names to the thief's key until the person resets it.
//
// NOTHING HERE LOGS A BODY, A ROW, A KEY OR THE TOKEN. Log lines carry ids and counts; error answers
// carry codes.

// The error codes these routes answer with ({"error": code}).
const (
	teamNamesInvalid        = "invalid"
	teamNamesTooLarge       = "too_large"
	teamNamesRefused        = "entries_refused"
	teamNamesReauthRequired = "reauth_required"
	teamNamesKeyInUse       = "key_in_use"
	teamNamesNoKey          = "no_key"
	teamNamesUnavailable    = "unavailable"
	teamNamesFailed         = "failed"
)

// The write outcomes (pulse_team_names_writes_total).
const (
	writeOK             = "ok"
	writeStaleKey       = "stale_key"
	writeNotMember      = "not_member"
	writeInvalid        = "invalid"
	writeTooLarge       = "too_large"
	writeReauthRequired = "reauth_required"
	writeError          = "error"
)

// teamNamesMaxEntries bounds one PUT (design §6.5).
const teamNamesMaxEntries = 500

// teamNamesMaxTokenLen bounds the re-auth token this service forwards to ciphera-id: theirs is 43
// characters (32 bytes, base64url). Anything far longer is not one, and is refused without a call.
const teamNamesMaxTokenLen = 256

// Per-person write limits (design §6.5), fixed one-minute windows on the shared Redis.
const (
	teamKeyRateLimit   = 5  // POST and PUT /me/team-key together: ciphera-id's own sensitive tier
	teamNamesRateLimit = 30 // PUT .../team-names and DELETE /me/team-names together
)

// teamNamesStore is what the routes read and write: *database.Client in production.
type teamNamesStore interface {
	orgMemberRoleReader
	GetTeamIdentityKey(ctx context.Context, userID string) (*database.TeamIdentityKey, error)
	TeamPublicKeyTaken(ctx context.Context, publicKey []byte, userID string) (bool, error)
	InsertTeamIdentityKey(ctx context.Context, userID string, publicKey, keyID, sealedPrivateKey []byte) (*database.TeamIdentityKey, bool, error)
	ResetTeamIdentityKey(ctx context.Context, userID string, publicKey, keyID, sealedPrivateKey []byte) (*database.TeamIdentityKey, database.TeamNamesErasure, error)
	GetTeamNamesDirectory(ctx context.Context, orgID, userID string) (*database.TeamNamesDirectory, error)
	PutTeamSealedNames(ctx context.Context, orgID, senderID string, entries []database.TeamNameEntry) ([]database.TeamNameRefusal, error)
	DeleteTeamSealedNamesBySender(ctx context.Context, senderID string) (int64, error)
}

// reauthConsumer spends a re-auth token at ciphera-id: identity.ReauthConsumer, in tests too, against a
// fake of ciphera-id's endpoint.
type reauthConsumer interface {
	Configured() bool
	Consume(ctx context.Context, token, purpose, userID string) error
}

// proofKeyReader asks ciphera-id whether a person has a vault-proof key: *identity.Client, in tests too,
// against a fake of ciphera-id's identity read.
type proofKeyReader interface {
	VaultProofRegistered(ctx context.Context, userID string) (bool, error)
}

// TeamNamesRoutes holds what the team-names routes need.
type TeamNamesRoutes struct {
	DB       teamNamesStore
	Reauth   reauthConsumer
	Identity proofKeyReader
}

// MountTeamNames registers the routes on the session-authenticated /api/v1/me and /api/v1/organizations
// groups. rdb nil (tests, local development) mounts them without the per-person limits. The caller mounts
// them only when the re-auth consumer is configured (REAUTH_CONSUME_PULSE_SECRET): without it no key could
// ever be reset, so none of the routes start.
func MountTeamNames(me, orgs *gin.RouterGroup, rdb *redis.Client, h *TeamNamesRoutes) {
	if h.Reauth == nil || !h.Reauth.Configured() || h.Identity == nil || h.DB == nil {
		// * A key route with no way to check the proof, or a route with no store behind it, must not
		// * start: it would fail in ways that read as the person's fault.
		panic("api: MountTeamNames needs the database, a configured re-auth consumer and the identity read")
	}
	keyLimit := teamNamesLimit(rdb, "key", teamKeyRateLimit)
	writeLimit := teamNamesLimit(rdb, "writes", teamNamesRateLimit)

	// * Each gate runs before the limiter and before the no-store headers: a non-member gets exactly the
	// * members route's 404 and never a 429, and the key limit counts the canonical id the person gate
	// * leaves.
	me.GET("/team-key", personGate, NoCacheMiddleware(), h.getKey)
	me.POST("/team-key", personGate, keyLimit, h.publishKey)
	me.PUT("/team-key", personGate, keyLimit, h.resetKey)
	me.DELETE("/team-names", writeLimit, h.clearNames)

	orgs.GET("/:id/team-names", h.teamGate, NoCacheMiddleware(), h.getDirectory)
	orgs.PUT("/:id/team-names", h.teamGate, writeLimit, h.putNames)
}

// teamNamesLimit is a fixed one-minute window per person, shared by every route given the same bucket.
// It reuses the tiered limiter's script and in-memory fallback.
func teamNamesLimit(rdb *redis.Client, bucket string, limit int) gin.HandlerFunc {
	if rdb == nil {
		return func(c *gin.Context) { c.Next() }
	}
	const window = time.Minute
	return func(c *gin.Context) {
		key := "pulse:ratelimit:team_names:" + bucket + ":" + c.GetString("userID")
		n, err := atomicIncrScript.Run(c.Request.Context(), rdb, []string{key}, int(window.Seconds())).Int64()
		if err != nil {
			slog.Error("team names rate limit: redis unavailable, using in-memory fallback", "error", err)
			if memFallback.Check(key, limit) {
				c.Next()
				return
			}
			n = int64(limit) + 1
		}
		if n > int64(limit) {
			c.Header("Retry-After", strconv.Itoa(int(window.Seconds())))
			apierror.RateLimitExceeded(int(window.Seconds())).Abort(c)
			return
		}
		c.Next()
	}
}

// canonicalUserID is the caller's id in the form Postgres returns uuids in, so it compares with ids read
// back from the database. requireUserID has written the 401 when ok is false.
func canonicalUserID(c *gin.Context) (string, bool) {
	userID, ok := requireUserID(c)
	if !ok {
		return "", false
	}
	id, err := uuid.Parse(userID)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid user context"})
		return "", false
	}
	return id.String(), true
}

// personGate lets any signed-in person through to the key routes, in whatever teams or none, and leaves
// their canonical id for the handlers and for the key limit after it. A request without a valid person is
// answered 401 (canonicalUserID).
func personGate(c *gin.Context) {
	userID, ok := canonicalUserID(c)
	if !ok {
		c.Abort()
		return
	}
	c.Set("userID", userID)
	c.Next()
}

// teamGate checks membership of the PATH's team exactly as the members route does (a non-member gets
// its 404), and leaves the caller and the team for the handlers.
func (h *TeamNamesRoutes) teamGate(c *gin.Context) {
	orgID, ok := RequireUUIDParam(c, "id")
	if !ok {
		c.Abort()
		return
	}
	userID, ok := canonicalUserID(c)
	if !ok {
		c.Abort()
		return
	}
	if _, ok := requireOrgMembership(c, h.DB, orgID, userID); !ok {
		c.Abort()
		return
	}
	c.Set("userID", userID)
	c.Set(teamNamesOrgKey, uuid.MustParse(orgID).String())
	c.Next()
}

const teamNamesOrgKey = "teamNamesOrgID"

func teamNamesWrite(outcome string) { metrics.TeamNamesWritesTotal.WithLabelValues(outcome).Inc() }

func teamNamesInvalidField(c *gin.Context, field string) {
	teamNamesWrite(writeInvalid)
	c.JSON(http.StatusBadRequest, gin.H{"error": teamNamesInvalid, "field": field})
}

// teamKeyResponse is a person's key row. Byte fields are standard base64, as encoding/json writes them.
type teamKeyResponse struct {
	KeyID            []byte    `json:"key_id"`
	PublicKey        []byte    `json:"public_key"`
	SealedPrivateKey []byte    `json:"sealed_private_key"`
	CreatedAt        time.Time `json:"created_at"`
}

func newTeamKeyResponse(k *database.TeamIdentityKey) teamKeyResponse {
	return teamKeyResponse{KeyID: k.KeyID, PublicKey: k.PublicKey, SealedPrivateKey: k.SealedPrivateKey, CreatedAt: k.CreatedAt}
}

// getKey is GET /api/v1/me/team-key: the caller's own row, or 404 no_key.
func (h *TeamNamesRoutes) getKey(c *gin.Context) {
	userID := c.GetString("userID")
	k, err := h.DB.GetTeamIdentityKey(c.Request.Context(), userID)
	if err != nil {
		slog.Error("team names: read the caller's key failed", "user_id", userID, "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": teamNamesFailed})
		return
	}
	if k == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": teamNamesNoKey})
		return
	}
	c.JSON(http.StatusOK, newTeamKeyResponse(k))
}

// teamKeyRequest is the body of POST and PUT /api/v1/me/team-key. Byte fields are standard base64. The
// re-auth token is the proof: purpose tkp for a first key (POST, absent while the account has no vault-proof
// key), tmk for a reset (PUT).
type teamKeyRequest struct {
	ReauthToken      string `json:"reauth_token"`
	PublicKey        []byte `json:"public_key"`
	SealedPrivateKey []byte `json:"sealed_private_key"`
}

// readTeamKeyRequest decodes the body and checks the key and the envelope; ok is false when the 400 is
// written. The token is checked where it is spent (spendTeamKeyToken).
func readTeamKeyRequest(c *gin.Context) (teamKeyRequest, bool) {
	var req teamKeyRequest
	if err := json.NewDecoder(c.Request.Body).Decode(&req); err != nil {
		teamNamesInvalidField(c, "body")
		return req, false
	}
	switch {
	case teamnames.ValidatePublicKey(req.PublicKey) != nil:
		teamNamesInvalidField(c, "public_key")
	case teamnames.ValidateSealedPrivateKey(req.SealedPrivateKey) != nil:
		teamNamesInvalidField(c, "sealed_private_key")
	default:
		return req, true
	}
	return req, false
}

// spendTeamKeyToken has ciphera-id spend the token for purpose; ok is false when the answer is written: 401
// reauth_required for a missing token or for ciphera-id's verdict, 503 when it could not be asked (never
// the person's fault). A token that is blank or too long to be one is refused without a call.
func (h *TeamNamesRoutes) spendTeamKeyToken(c *gin.Context, userID, token, purpose string) bool {
	if strings.TrimSpace(token) == "" || len(token) > teamNamesMaxTokenLen {
		teamNamesWrite(writeReauthRequired)
		c.JSON(http.StatusUnauthorized, gin.H{"error": teamNamesReauthRequired})
		return false
	}
	err := h.Reauth.Consume(c.Request.Context(), token, purpose, userID)
	switch {
	case err == nil:
		return true
	case stderrors.Is(err, accounts.ErrReauthRefused):
		teamNamesWrite(writeReauthRequired)
		c.JSON(http.StatusUnauthorized, gin.H{"error": teamNamesReauthRequired})
	default:
		teamNamesWrite(writeError)
		slog.Error("team names: the re-auth token could not be checked at ciphera-id", "user_id", userID, "error", err)
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": teamNamesUnavailable})
	}
	return false
}

// firstKeyNeedsNoProof asks ciphera-id whether the person has a vault-proof key, for a first key that came
// without a token; ok is false when the answer is written: 401 reauth_required for an account that has one
// (its browser makes the proof and returns with a tkp token), 503 when ciphera-id could not be asked. A
// failed read is never taken as "no proof key", which would let the key in without a proof.
func (h *TeamNamesRoutes) firstKeyNeedsNoProof(c *gin.Context, userID string) bool {
	registered, err := h.Identity.VaultProofRegistered(c.Request.Context(), userID)
	switch {
	case err != nil:
		teamNamesWrite(writeError)
		slog.Error("team names: whether the person has a vault-proof key could not be read at ciphera-id", "user_id", userID, "error", err)
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": teamNamesUnavailable})
		return false
	case registered:
		teamNamesWrite(writeReauthRequired)
		c.JSON(http.StatusUnauthorized, gin.H{"error": teamNamesReauthRequired})
		return false
	}
	return true
}

// publicKeyFree answers 409 key_in_use, before any token is spent or ciphera-id is asked anything, for a
// public key someone else holds.
func (h *TeamNamesRoutes) publicKeyFree(c *gin.Context, userID string, publicKey []byte) bool {
	taken, err := h.DB.TeamPublicKeyTaken(c.Request.Context(), publicKey, userID)
	if err != nil {
		teamNamesWrite(writeError)
		slog.Error("team names: public key lookup failed", "user_id", userID, "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": teamNamesFailed})
		return false
	}
	if taken {
		teamNamesWrite(writeInvalid)
		c.JSON(http.StatusConflict, gin.H{"error": teamNamesKeyInUse})
		return false
	}
	return true
}

// teamKeyWriteFailed answers a failed key write: someone else's key, an erased account, or a failure.
func teamKeyWriteFailed(c *gin.Context, userID string, err error) {
	switch {
	case stderrors.Is(err, database.ErrTeamKeyInUse):
		teamNamesWrite(writeInvalid)
		c.JSON(http.StatusConflict, gin.H{"error": teamNamesKeyInUse})
	case stderrors.Is(err, database.ErrUserErased):
		teamNamesWrite(writeError)
		c.JSON(http.StatusForbidden, gin.H{"error": accountDeletedMessage, "code": "ACCOUNT_DELETED"})
	default:
		teamNamesWrite(writeError)
		slog.Error("team names: key write failed", "user_id", userID, "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": teamNamesFailed})
	}
}

// publishKey is POST /api/v1/me/team-key: the person's FIRST key, never an overwrite. A row that stands
// already is answered 200 as it is, and a public key someone else holds 409 key_in_use, both before ciphera-id
// is asked anything, so neither spends a token. Then the proof: a token is spent at ciphera-id for purpose
// tkp; without one, the key is taken only while ciphera-id says the person has no vault-proof key. Then the
// key is inserted: 201 when this browser's key became the person's, 200 with the row another device inserted
// meanwhile (the browser adopts it; the same vault key opens it).
func (h *TeamNamesRoutes) publishKey(c *gin.Context) {
	userID := c.GetString("userID")
	req, ok := readTeamKeyRequest(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	existing, err := h.DB.GetTeamIdentityKey(ctx, userID)
	if err != nil {
		teamNamesWrite(writeError)
		slog.Error("team names: read the caller's key failed", "user_id", userID, "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": teamNamesFailed})
		return
	}
	if existing != nil {
		teamNamesWrite(writeOK)
		c.JSON(http.StatusOK, newTeamKeyResponse(existing))
		return
	}
	if !h.publicKeyFree(c, userID, req.PublicKey) {
		return
	}
	if req.ReauthToken != "" {
		if !h.spendTeamKeyToken(c, userID, req.ReauthToken, accounts.ReauthPurposeTeamKeyProof) {
			return
		}
	} else if !h.firstKeyNeedsNoProof(c, userID) {
		return
	}
	k, created, err := h.DB.InsertTeamIdentityKey(ctx, userID, req.PublicKey, teamnames.KeyID(req.PublicKey), req.SealedPrivateKey)
	if err != nil {
		teamKeyWriteFailed(c, userID, err)
		return
	}
	teamNamesWrite(writeOK)
	if created {
		c.JSON(http.StatusCreated, newTeamKeyResponse(k))
		return
	}
	c.JSON(http.StatusOK, newTeamKeyResponse(k))
}

// resetKey is PUT /api/v1/me/team-key: a new key, after ciphera-id spends the token. In one
// transaction the old row goes, with every row sealed to or by the person in every team (kept rows in
// teams they left included), and the new one is inserted. Teammates re-seal at their next session.
func (h *TeamNamesRoutes) resetKey(c *gin.Context) {
	userID := c.GetString("userID")
	req, ok := readTeamKeyRequest(c)
	if !ok {
		return
	}
	if !h.publicKeyFree(c, userID, req.PublicKey) || !h.spendTeamKeyToken(c, userID, req.ReauthToken, accounts.ReauthPurposeTeamKey) {
		return
	}
	k, removed, err := h.DB.ResetTeamIdentityKey(c.Request.Context(), userID, req.PublicKey, teamnames.KeyID(req.PublicKey), req.SealedPrivateKey)
	if err != nil {
		teamKeyWriteFailed(c, userID, err)
		return
	}
	teamNamesWrite(writeOK)
	slog.Info("team names: key reset", "user_id", userID, "keys_removed", removed.Keys,
		"sent_rows_removed", removed.SentRows, "received_rows_removed", removed.ReceivedRows,
		"sent_emails_removed", removed.EmailsSent, "received_emails_removed", removed.EmailsReceived)
	c.JSON(http.StatusOK, newTeamKeyResponse(k))
}

// clearNames is DELETE /api/v1/me/team-names: every row the caller sealed, in every team, current or
// left (they cleared their name). It asks for no membership, so a person can always withdraw.
func (h *TeamNamesRoutes) clearNames(c *gin.Context) {
	userID, ok := canonicalUserID(c)
	if !ok {
		return
	}
	n, err := h.DB.DeleteTeamSealedNamesBySender(c.Request.Context(), userID)
	if err != nil {
		teamNamesWrite(writeError)
		slog.Error("team names: clearing the caller's rows failed", "user_id", userID, "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": teamNamesFailed})
		return
	}
	teamNamesWrite(writeOK)
	slog.Info("team names: name cleared", "user_id", userID, "rows", n)
	c.Status(http.StatusNoContent)
}

// The directory's wire shape (design §6.2). Byte fields are standard base64; every list is an array,
// never null.
type teamDirectoryKeyJSON struct {
	UserID    string `json:"user_id"`
	PublicKey []byte `json:"public_key"`
}

type teamSealedForMeJSON struct {
	SenderID       string `json:"sender_id"`
	SenderKeyID    []byte `json:"sender_key_id"`
	RecipientKeyID []byte `json:"recipient_key_id"`
	Sealed         []byte `json:"sealed"`
}

// teamSealedMineJSON carries SHA-256 of the stored row, never the row: the sender's browser cannot open its
// own rows, and its name tag binds this hash.
type teamSealedMineJSON struct {
	RecipientID    string `json:"recipient_id"`
	RecipientKeyID []byte `json:"recipient_key_id"`
	NameTag        []byte `json:"name_tag"`
	SealedHash     []byte `json:"sealed_hash"`
}

type teamDirectoryResponse struct {
	Keys  []teamDirectoryKeyJSON `json:"keys"`
	ForMe []teamSealedForMeJSON  `json:"for_me"`
	Mine  []teamSealedMineJSON   `json:"mine"`
}

// getDirectory is GET /api/v1/organizations/:id/team-names: the team's public keys, the rows sealed for
// the caller, and the metadata of the rows the caller sealed. 422 too_large for a team over 500 members.
func (h *TeamNamesRoutes) getDirectory(c *gin.Context) {
	userID, orgID := c.GetString("userID"), c.GetString(teamNamesOrgKey)
	dir, err := h.DB.GetTeamNamesDirectory(c.Request.Context(), orgID, userID)
	if stderrors.Is(err, database.ErrTeamTooLarge) {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": teamNamesTooLarge})
		return
	}
	if err != nil {
		slog.Error("team names: directory read failed", "org_id", orgID, "user_id", userID, "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": teamNamesFailed})
		return
	}
	out := teamDirectoryResponse{
		Keys:  make([]teamDirectoryKeyJSON, 0, len(dir.Keys)),
		ForMe: make([]teamSealedForMeJSON, 0, len(dir.ForMe)),
		Mine:  make([]teamSealedMineJSON, 0, len(dir.Mine)),
	}
	for _, k := range dir.Keys {
		out.Keys = append(out.Keys, teamDirectoryKeyJSON{UserID: k.UserID, PublicKey: k.PublicKey})
	}
	for _, r := range dir.ForMe {
		out.ForMe = append(out.ForMe, teamSealedForMeJSON{SenderID: r.SenderID, SenderKeyID: r.SenderKeyID, RecipientKeyID: r.RecipientKeyID, Sealed: r.Sealed})
	}
	for _, r := range dir.Mine {
		out.Mine = append(out.Mine, teamSealedMineJSON{RecipientID: r.RecipientID, RecipientKeyID: r.RecipientKeyID, NameTag: r.NameTag, SealedHash: r.SealedHash})
	}
	c.JSON(http.StatusOK, out)
}

// teamNamesPutRequest is the body of PUT /api/v1/organizations/:id/team-names. There is no sender in it:
// the sender is the session's person, always, and any sender a body names is ignored.
type teamNamesPutRequest struct {
	Entries []teamNameEntryRequest `json:"entries"`
}

type teamNameEntryRequest struct {
	RecipientID    string `json:"recipient_id"`
	RecipientKeyID []byte `json:"recipient_key_id"`
	SenderKeyID    []byte `json:"sender_key_id"`
	NameTag        []byte `json:"name_tag"`
	Sealed         []byte `json:"sealed"`
}

// putNames is PUT /api/v1/organizations/:id/team-names: the caller's rows for the team, all or nothing.
// 409 entries_refused lists each entry whose key id is not the current one (stale_key) or whose recipient
// is no longer a member (not_member, the race between the browser's GET and this PUT), and writes nothing.
func (h *TeamNamesRoutes) putNames(c *gin.Context) {
	userID, orgID := c.GetString("userID"), c.GetString(teamNamesOrgKey)
	var req teamNamesPutRequest
	if err := json.NewDecoder(c.Request.Body).Decode(&req); err != nil {
		teamNamesInvalidField(c, "body")
		return
	}
	if len(req.Entries) > teamNamesMaxEntries {
		teamNamesWrite(writeTooLarge)
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": teamNamesTooLarge})
		return
	}
	if len(req.Entries) == 0 {
		teamNamesInvalidField(c, "entries")
		return
	}
	entries := make([]database.TeamNameEntry, 0, len(req.Entries))
	seen := make(map[string]bool, len(req.Entries))
	for i, e := range req.Entries {
		field := "entries[" + strconv.Itoa(i) + "]."
		recipient, err := uuid.Parse(e.RecipientID)
		switch {
		case err != nil || recipient.String() == userID || seen[recipient.String()]:
			teamNamesInvalidField(c, field+"recipient_id")
			return
		case teamnames.ValidateKeyID(e.RecipientKeyID) != nil:
			teamNamesInvalidField(c, field+"recipient_key_id")
			return
		case teamnames.ValidateKeyID(e.SenderKeyID) != nil:
			teamNamesInvalidField(c, field+"sender_key_id")
			return
		case teamnames.ValidateNameTag(e.NameTag) != nil:
			teamNamesInvalidField(c, field+"name_tag")
			return
		case teamnames.ValidateSealed(e.Sealed) != nil:
			teamNamesInvalidField(c, field+"sealed")
			return
		}
		seen[recipient.String()] = true
		entries = append(entries, database.TeamNameEntry{
			RecipientID: recipient.String(), RecipientKeyID: e.RecipientKeyID, SenderKeyID: e.SenderKeyID,
			NameTag: e.NameTag, Sealed: e.Sealed,
		})
	}

	refused, err := h.DB.PutTeamSealedNames(c.Request.Context(), orgID, userID, entries)
	switch {
	case stderrors.Is(err, database.ErrNotTeamMember):
		// * The caller left or was removed between the gate and the write.
		teamNamesWrite(writeNotMember)
		c.JSON(http.StatusNotFound, gin.H{"error": notFoundMessage})
		return
	case stderrors.Is(err, database.ErrTeamTooLarge):
		teamNamesWrite(writeTooLarge)
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": teamNamesTooLarge})
		return
	case err != nil:
		teamNamesWrite(writeError)
		slog.Error("team names: write failed", "org_id", orgID, "user_id", userID, "entries", len(entries), "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": teamNamesFailed})
		return
	}
	if len(refused) > 0 {
		outcome := writeStaleKey
		for _, r := range refused {
			if r.Reason == database.TeamNameNotMember {
				outcome = writeNotMember
				break
			}
		}
		teamNamesWrite(outcome)
		c.JSON(http.StatusConflict, gin.H{"error": teamNamesRefused, "refused": refused})
		return
	}
	teamNamesWrite(writeOK)
	c.Status(http.StatusNoContent)
}
