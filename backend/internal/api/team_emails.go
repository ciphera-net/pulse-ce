package api

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/teamnames"
)

// Team members' email addresses, end-to-end encrypted for the team's owners and admins, the server's routes
// (design an internal note §16; rulings R73 to R77). The same keys and the
// same row size as the team names (team_names.go), and one more rule: a row is sealed only FOR an owner or an
// admin. The server stores the rows and cannot read them.
//
//   - GET and PUT /api/v1/organizations/:id/team-emails take the team from the PATH, as the team-names routes
//     do, and check membership of it as the members route does: a non-member gets its 404.
//   - The gate keeps the caller's role: `for_me` is served to an owner or an admin of the team, and to nobody
//     else, even if a row for them existed.
//   - DELETE /api/v1/me/team-emails, the twin of DELETE /api/v1/me/team-names, withdraws every row the caller
//     sealed, in every team, current or left. It asks for no membership on purpose, as the names DELETE does:
//     an address that stops being shareable can always be taken back. An erasure or a key reset removes the
//     rows too, through the key row.
//
// The directory serves the public key of every person it names (each recipient, each sender of a row for the
// caller), so the feature reads nothing from the team-names directory. A person publishes their key through
// /api/v1/me/team-key, a team-names route; that is why these routes are mounted beside the team-names routes.
//
// NOTHING HERE LOGS A BODY, A ROW OR A KEY. Log lines carry ids and counts; error answers carry codes.

// teamEmailsStore is what the routes read and write: *database.Client in production.
type teamEmailsStore interface {
	orgMemberRoleReader
	GetTeamEmailsDirectory(ctx context.Context, orgID, userID string, ownerOrAdmin bool) (*database.TeamEmailsDirectory, error)
	PutTeamSealedEmails(ctx context.Context, orgID, senderID string, entries []database.TeamEmailEntry) ([]database.TeamEmailRefusal, error)
	DeleteTeamSealedEmailsBySender(ctx context.Context, senderID string) (int64, error)
}

// TeamEmailsRoutes holds what the team-emails routes need.
type TeamEmailsRoutes struct {
	DB teamEmailsStore
}

// The context keys the gate leaves for the handlers.
const (
	teamEmailsOrgKey  = "teamEmailsOrgID"
	teamEmailsRoleKey = "teamEmailsRole"
)

// writeNotAdmin is the email write's own outcome (pulse_team_emails_writes_total) beside the names write's: a
// recipient who is neither an owner nor an admin now. Its other outcomes are the names write's constants.
const writeNotAdmin = "not_admin"

// MountTeamEmails registers the routes on the session-authenticated /api/v1/me and /api/v1/organizations
// groups. rdb nil (tests, local development) mounts them without the per-person limit. The caller mounts them
// beside the team-names routes and under the same condition: without those routes no key exists to seal to.
func MountTeamEmails(me, orgs *gin.RouterGroup, rdb *redis.Client, h *TeamEmailsRoutes) {
	if h.DB == nil {
		// * A route with no store behind it must not start.
		panic("api: MountTeamEmails needs the database")
	}
	// * The names write limit, in a bucket of its own shared by the PUT and the DELETE (as the names PUT and
	// * DELETE share theirs): the email pass of a visit never spends the name pass's.
	writeLimit := teamNamesLimit(rdb, "email_writes", teamNamesRateLimit)

	// * The gate runs before the limiter and before the no-store headers, so a non-member gets exactly the
	// * members route's 404 and never a 429. The DELETE has no gate: it asks for no membership.
	me.DELETE("/team-emails", writeLimit, h.clearEmails)
	orgs.GET("/:id/team-emails", h.gate, NoCacheMiddleware(), h.getDirectory)
	orgs.PUT("/:id/team-emails", h.gate, writeLimit, h.putEmails)
}

// clearEmails is DELETE /api/v1/me/team-emails: every email row the caller sealed, in every team, current or
// left (the caller took their address back). It asks for no membership, so a person can always withdraw it.
func (h *TeamEmailsRoutes) clearEmails(c *gin.Context) {
	userID, ok := canonicalUserID(c)
	if !ok {
		return
	}
	n, err := h.DB.DeleteTeamSealedEmailsBySender(c.Request.Context(), userID)
	if err != nil {
		teamEmailsWrite(writeError)
		slog.Error("team emails: withdrawing the caller's rows failed", "user_id", userID, "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": teamNamesFailed})
		return
	}
	teamEmailsWrite(writeOK)
	slog.Info("team emails: address withdrawn", "user_id", userID, "rows", n)
	c.Status(http.StatusNoContent)
}

// gate checks membership of the PATH's team exactly as the members route does (a non-member gets its 404),
// and keeps the caller's role slug.
func (h *TeamEmailsRoutes) gate(c *gin.Context) {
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
	role, ok := requireOrgMembership(c, h.DB, orgID, userID)
	if !ok {
		c.Abort()
		return
	}
	c.Set("userID", userID)
	c.Set(teamEmailsOrgKey, uuid.MustParse(orgID).String())
	c.Set(teamEmailsRoleKey, role)
	c.Next()
}

func teamEmailsWrite(outcome string) { metrics.TeamEmailsWritesTotal.WithLabelValues(outcome).Inc() }

func teamEmailsInvalidField(c *gin.Context, field string) {
	teamEmailsWrite(writeInvalid)
	c.JSON(http.StatusBadRequest, gin.H{"error": teamNamesInvalid, "field": field})
}

// The directory's wire shape (design §16.3). Byte fields are standard base64; every list is an array, never
// null. keys and for_me have the team-names directory's shapes.
type teamEmailRecipientJSON struct {
	UserID string `json:"user_id"`
}

// teamSealedEmailMineJSON carries SHA-256 of the stored row, never the row: the email tag binds this hash.
type teamSealedEmailMineJSON struct {
	RecipientID    string `json:"recipient_id"`
	RecipientKeyID []byte `json:"recipient_key_id"`
	EmailTag       []byte `json:"email_tag"`
	SealedHash     []byte `json:"sealed_hash"`
}

type teamEmailsDirectoryResponse struct {
	Keys       []teamDirectoryKeyJSON    `json:"keys"`
	Recipients []teamEmailRecipientJSON  `json:"recipients"`
	ForMe      []teamSealedForMeJSON     `json:"for_me"`
	Mine       []teamSealedEmailMineJSON `json:"mine"`
}

// getDirectory is GET /api/v1/organizations/:id/team-emails: whom the caller seals for (the owners and admins
// with a key, the caller left out), the rows sealed for the caller (only when the caller is an owner or an
// admin), the public key of every person those two lists name, and the metadata of the rows the caller sealed.
// 422 too_large for a team over 500 members.
func (h *TeamEmailsRoutes) getDirectory(c *gin.Context) {
	userID, orgID := c.GetString("userID"), c.GetString(teamEmailsOrgKey)
	ownerOrAdmin := isOwnerOrAdmin(c.GetString(teamEmailsRoleKey))
	dir, err := h.DB.GetTeamEmailsDirectory(c.Request.Context(), orgID, userID, ownerOrAdmin)
	if stderrors.Is(err, database.ErrTeamTooLarge) {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": teamNamesTooLarge})
		return
	}
	if err != nil {
		slog.Error("team emails: directory read failed", "org_id", orgID, "user_id", userID, "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": teamNamesFailed})
		return
	}
	out := teamEmailsDirectoryResponse{
		Keys:       make([]teamDirectoryKeyJSON, 0, len(dir.Keys)),
		Recipients: make([]teamEmailRecipientJSON, 0, len(dir.Recipients)),
		ForMe:      make([]teamSealedForMeJSON, 0, len(dir.ForMe)),
		Mine:       make([]teamSealedEmailMineJSON, 0, len(dir.Mine)),
	}
	for _, k := range dir.Keys {
		out.Keys = append(out.Keys, teamDirectoryKeyJSON{UserID: k.UserID, PublicKey: k.PublicKey})
	}
	for _, id := range dir.Recipients {
		out.Recipients = append(out.Recipients, teamEmailRecipientJSON{UserID: id})
	}
	for _, r := range dir.ForMe {
		out.ForMe = append(out.ForMe, teamSealedForMeJSON{SenderID: r.SenderID, SenderKeyID: r.SenderKeyID, RecipientKeyID: r.RecipientKeyID, Sealed: r.Sealed})
	}
	for _, r := range dir.Mine {
		out.Mine = append(out.Mine, teamSealedEmailMineJSON{RecipientID: r.RecipientID, RecipientKeyID: r.RecipientKeyID, EmailTag: r.EmailTag, SealedHash: r.SealedHash})
	}
	c.JSON(http.StatusOK, out)
}

// teamEmailsPutRequest is the body of PUT /api/v1/organizations/:id/team-emails. There is no sender in it: the
// sender is the session's person, always, and any sender a body names is ignored.
type teamEmailsPutRequest struct {
	Entries []teamEmailEntryRequest `json:"entries"`
}

type teamEmailEntryRequest struct {
	RecipientID    string `json:"recipient_id"`
	RecipientKeyID []byte `json:"recipient_key_id"`
	SenderKeyID    []byte `json:"sender_key_id"`
	EmailTag       []byte `json:"email_tag"`
	Sealed         []byte `json:"sealed"`
}

// putEmails is PUT /api/v1/organizations/:id/team-emails: the caller's rows for the team, all or nothing. The
// shape checks are the names write's (a row is the same 594 bytes, version 1, an ephemeral key on P-256; an
// email tag is 16 bytes, like a name tag). 409 entries_refused lists each entry whose recipient is no longer a
// member (not_member), is a member but neither an owner nor an admin now (not_admin, the race between the
// browser's GET and this PUT, or a stale view of the roles), or whose key id is not the current one
// (stale_key), and writes nothing.
func (h *TeamEmailsRoutes) putEmails(c *gin.Context) {
	userID, orgID := c.GetString("userID"), c.GetString(teamEmailsOrgKey)
	var req teamEmailsPutRequest
	if err := json.NewDecoder(c.Request.Body).Decode(&req); err != nil {
		teamEmailsInvalidField(c, "body")
		return
	}
	if len(req.Entries) > teamNamesMaxEntries {
		teamEmailsWrite(writeTooLarge)
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": teamNamesTooLarge})
		return
	}
	if len(req.Entries) == 0 {
		teamEmailsInvalidField(c, "entries")
		return
	}
	entries := make([]database.TeamEmailEntry, 0, len(req.Entries))
	seen := make(map[string]bool, len(req.Entries))
	for i, e := range req.Entries {
		field := "entries[" + strconv.Itoa(i) + "]."
		recipient, err := uuid.Parse(e.RecipientID)
		switch {
		case err != nil || recipient.String() == userID || seen[recipient.String()]:
			teamEmailsInvalidField(c, field+"recipient_id")
			return
		case teamnames.ValidateKeyID(e.RecipientKeyID) != nil:
			teamEmailsInvalidField(c, field+"recipient_key_id")
			return
		case teamnames.ValidateKeyID(e.SenderKeyID) != nil:
			teamEmailsInvalidField(c, field+"sender_key_id")
			return
		case teamnames.ValidateNameTag(e.EmailTag) != nil: // the same 16 bytes; the server has no opinion on either tag
			teamEmailsInvalidField(c, field+"email_tag")
			return
		case teamnames.ValidateSealed(e.Sealed) != nil:
			teamEmailsInvalidField(c, field+"sealed")
			return
		}
		seen[recipient.String()] = true
		entries = append(entries, database.TeamEmailEntry{
			RecipientID: recipient.String(), RecipientKeyID: e.RecipientKeyID, SenderKeyID: e.SenderKeyID,
			EmailTag: e.EmailTag, Sealed: e.Sealed,
		})
	}

	refused, err := h.DB.PutTeamSealedEmails(c.Request.Context(), orgID, userID, entries)
	switch {
	case stderrors.Is(err, database.ErrNotTeamMember):
		// * The caller left or was removed between the gate and the write.
		teamEmailsWrite(writeNotMember)
		c.JSON(http.StatusNotFound, gin.H{"error": notFoundMessage})
		return
	case stderrors.Is(err, database.ErrTeamTooLarge):
		teamEmailsWrite(writeTooLarge)
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": teamNamesTooLarge})
		return
	case err != nil:
		teamEmailsWrite(writeError)
		slog.Error("team emails: write failed", "org_id", orgID, "user_id", userID, "entries", len(entries), "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": teamNamesFailed})
		return
	}
	if len(refused) > 0 {
		teamEmailsWrite(teamEmailsRefusalOutcome(refused))
		c.JSON(http.StatusConflict, gin.H{"error": teamNamesRefused, "refused": refused})
		return
	}
	teamEmailsWrite(writeOK)
	c.Status(http.StatusNoContent)
}

// teamEmailsRefusalOutcome is a refused batch's metric outcome: not_member before not_admin before stale_key,
// the order the write checks them in.
func teamEmailsRefusalOutcome(refused []database.TeamEmailRefusal) string {
	outcome := writeStaleKey
	for _, r := range refused {
		switch r.Reason {
		case database.TeamNameNotMember:
			return writeNotMember
		case database.TeamEmailNotAdmin:
			outcome = writeNotAdmin
		}
	}
	return outcome
}
