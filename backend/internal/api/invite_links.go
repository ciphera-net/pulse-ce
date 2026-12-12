package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/apierror"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// PULSE-92 Phase 5 (an internal note
// §3, §5): the five invite-link routes, ported from ciphera-id
// (internal/api/invite_links.go, internal/database/invite_links.go). Response
// shapes mirror ID's so the frontend's types do not change. Two routes name
// the team in the path and follow the same shape as organizations.go's
// handlers (RBAC via requireOrgMembership); the public preview and the
// accept route do not — a link's code, not a path team id, is the identity a
// caller presents.
//
// 🔑 role EXCLUDES 'owner' here — a deliberate Phase 5 narrowing from ID's
// three-role scheme (migration 199's own CHECK, and this file's binding tag
// below): Pulse enforces exactly one owner per team via the guarded transfer
// transaction, and an accepted owner-role invite would be a second, ungated
// way to create a second one. There is therefore no role-hierarchy check
// here either — ID's "only an owner may create an owner-role link" rule has
// nothing left to gate.

// createInviteLinkRequest is POST .../invite-links' body — same shape as
// ID's CreateInviteLinkRequest, role narrowed to admin/member (see above).
type createInviteLinkRequest struct {
	Name      string           `json:"name" binding:"required,max=100"`
	Role      string           `json:"role" binding:"required,oneof=admin member"`
	Metadata  *json.RawMessage `json:"metadata"`
	MaxUses   *int             `json:"max_uses"`
	ExpiresIn string           `json:"expires_in" binding:"required,oneof=1h 24h 7d 30d"`
}

// updateInviteLinkRequest is PATCH .../invite-links/:linkId's body.
type updateInviteLinkRequest struct {
	Name      string `json:"name" binding:"max=100"`
	MaxUses   *int   `json:"max_uses"`
	ExpiresIn string `json:"expires_in" binding:"omitempty,oneof=1h 24h 7d 30d"`
}

// parseExpiresIn maps the four allowed duration strings to a time.Duration —
// ported verbatim from ciphera-id, including its own fallback: an invalid
// string (unreachable through the API's own oneof binding on create, reachable
// through update's omitempty one only by an empty string, which this function
// never receives either — kept for exact parity with the ported test,
// TestParseExpiresIn_AllOptions) defaults to 7 days rather than panicking.
func parseExpiresIn(s string) time.Duration {
	switch s {
	case "1h":
		return time.Hour
	case "24h":
		return 24 * time.Hour
	case "7d":
		return 168 * time.Hour
	case "30d":
		return 720 * time.Hour
	default:
		return 168 * time.Hour // 7 days fallback
	}
}

// inviteLinkBaseURL resolves the base URL for a shareable /join/{code} link:
// the Origin header when present (so a call from pulse-frontend gets a link
// rooted at the origin that actually made it), else cfg.FrontendURL — the
// same Origin-preferred, configured-fallback shape id-backend's own
// inviteLinkBaseURL uses (there: cfg.AuthFrontendURL).
func inviteLinkBaseURL(c *gin.Context, cfg *config.Config) string {
	if origin := c.GetHeader("Origin"); origin != "" {
		return strings.TrimSuffix(origin, "/")
	}
	return strings.TrimSuffix(cfg.FrontendURL, "/")
}

// invite links reachability messages. Plain English, no "organization"/
// "workspace" word (PULSE-69 rule A) — "team" is fine here: every one of
// these sentences only exists on an invite-link surface, which requires a
// second person by definition.

// CreateInviteLinkHandler is POST /api/v1/organizations/:id/invite-links —
// owner or admin (§3).
func CreateInviteLinkHandler(db *database.Client, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		userID, ok := requireUserID(c)
		if !ok {
			return
		}
		role, ok := requireOrgMembership(c, db, orgID, userID)
		if !ok {
			return
		}
		if !isOwnerOrAdmin(role) {
			c.JSON(http.StatusForbidden, gin.H{"error": "Only owners or admins can create invite links."})
			return
		}

		var req createInviteLinkRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "A name, a role and an expiry are required.")
			return
		}
		if req.MaxUses != nil && *req.MaxUses < 1 {
			BadRequest(c, "Uses must be at least 1.")
			return
		}

		count, err := db.CountActiveInviteLinks(c.Request.Context(), orgID)
		if err != nil {
			slog.Error("count active invite links failed", "error", err, "org_id", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Something went wrong. Try again in a moment."})
			return
		}
		if count >= database.MaxInviteLinksPerOrg {
			c.JSON(http.StatusConflict, gin.H{
				"error":   "LINK_LIMIT",
				"message": fmt.Sprintf("You've reached the limit of %d active invite links.", database.MaxInviteLinksPerOrg),
			})
			return
		}

		rawCode, err := database.GenerateInviteCode()
		if err != nil {
			slog.Error("generate invite code failed", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not create this. Try again in a moment."})
			return
		}

		link := &database.InviteLink{
			OrganizationID: orgID,
			Name:           req.Name,
			Role:           req.Role,
			Metadata:       req.Metadata,
			MaxUses:        req.MaxUses,
			ExpiresAt:      time.Now().Add(parseExpiresIn(req.ExpiresIn)),
			CreatedBy:      &userID,
		}
		if err := db.CreateInviteLink(c.Request.Context(), link, rawCode, cfg.InviteLinkHMACKey, cfg.InviteLinkEncryptionKey); err != nil {
			slog.Error("create invite link failed", "error", err, "org_id", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not create this. Try again in a moment."})
			return
		}

		// Surfaced only on this response — the raw code cannot be recovered
		// from code_hash, and ListInviteLinksHandler clears it again after
		// decrypting code_encrypted just to rebuild the URL.
		link.Code = rawCode
		link.URL = inviteLinkBaseURL(c, cfg) + "/join/" + rawCode

		if err := db.InsertAuditLog(c.Request.Context(), orgID, &userID, nil, "invite_link_created", "invite_link", map[string]string{
			"invite_link_id": link.ID,
			"role":           link.Role,
		}); err != nil {
			slog.Error("audit log write failed", "error", err, "action", "invite_link_created", "orgID", orgID)
		}

		c.JSON(http.StatusCreated, link)
	}
}

// ListInviteLinksHandler is GET /api/v1/organizations/:id/invite-links —
// owner or admin (§3).
func ListInviteLinksHandler(db *database.Client, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		userID, ok := requireUserID(c)
		if !ok {
			return
		}
		role, ok := requireOrgMembership(c, db, orgID, userID)
		if !ok {
			return
		}
		if !isOwnerOrAdmin(role) {
			c.JSON(http.StatusForbidden, gin.H{"error": "Only owners or admins can view invite links."})
			return
		}

		links, decryptErrs := db.ListActiveInviteLinks(c.Request.Context(), orgID, cfg.InviteLinkEncryptionKey)
		for _, derr := range decryptErrs {
			slog.Error("invite link code decrypt failed", "error", derr, "org_id", orgID)
		}

		base := inviteLinkBaseURL(c, cfg)
		for i := range links {
			if links[i].Code != "" {
				links[i].URL = base + "/join/" + links[i].Code
			}
			// Clear the raw code from the list response — the URL already
			// carries it; a code is surfaced in the response body only once,
			// at creation (id-backend's own rule, kept unchanged).
			links[i].Code = ""
		}

		c.JSON(http.StatusOK, gin.H{"invite_links": links})
	}
}

// UpdateInviteLinkHandler is PATCH /api/v1/organizations/:id/invite-links/:linkId
// — owner or admin (§3). Writes NO audit row (§6 decision 6: the ruling named
// six audit labels and none of them covers an edit).
func UpdateInviteLinkHandler(db *database.Client, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		linkID, ok := RequireUUIDParam(c, "linkId")
		if !ok {
			return
		}
		userID, ok := requireUserID(c)
		if !ok {
			return
		}
		role, ok := requireOrgMembership(c, db, orgID, userID)
		if !ok {
			return
		}
		if !isOwnerOrAdmin(role) {
			c.JSON(http.StatusForbidden, gin.H{"error": "Only owners or admins can update invite links."})
			return
		}

		var req updateInviteLinkRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "Invalid request.")
			return
		}
		if req.MaxUses != nil && *req.MaxUses < 1 {
			BadRequest(c, "Uses must be at least 1.")
			return
		}

		params := database.UpdateInviteLinkParams{
			Name:          req.Name,
			MaxUses:       req.MaxUses,
			UpdateMaxUses: req.MaxUses != nil,
		}
		if req.ExpiresIn != "" {
			t := time.Now().Add(parseExpiresIn(req.ExpiresIn))
			params.ExpiresAt = &t
		}

		updated, err := db.UpdateInviteLink(c.Request.Context(), linkID, orgID, params)
		if errors.Is(err, database.ErrInviteLinkNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "Invite link not found."})
			return
		}
		if err != nil {
			slog.Error("update invite link failed", "error", err, "org_id", orgID, "link_id", linkID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save this. Try again in a moment."})
			return
		}
		c.JSON(http.StatusOK, updated)
	}
}

// RevokeInviteLinkHandler is DELETE /api/v1/organizations/:id/invite-links/:linkId
// — owner or admin (§3). Audits invite_link_revoked.
func RevokeInviteLinkHandler(db *database.Client, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		linkID, ok := RequireUUIDParam(c, "linkId")
		if !ok {
			return
		}
		userID, ok := requireUserID(c)
		if !ok {
			return
		}
		role, ok := requireOrgMembership(c, db, orgID, userID)
		if !ok {
			return
		}
		if !isOwnerOrAdmin(role) {
			c.JSON(http.StatusForbidden, gin.H{"error": "Only owners or admins can revoke invite links."})
			return
		}

		if err := db.RevokeInviteLink(c.Request.Context(), linkID, orgID); err != nil {
			if errors.Is(err, database.ErrInviteLinkNotFound) {
				c.JSON(http.StatusNotFound, gin.H{"error": "Invite link not found."})
				return
			}
			slog.Error("revoke invite link failed", "error", err, "org_id", orgID, "link_id", linkID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not revoke this. Try again in a moment."})
			return
		}

		if err := db.InsertAuditLog(c.Request.Context(), orgID, &userID, nil, "invite_link_revoked", "invite_link", map[string]string{
			"invite_link_id": linkID,
		}); err != nil {
			slog.Error("audit log write failed", "error", err, "action", "invite_link_revoked", "orgID", orgID)
		}

		c.Status(http.StatusNoContent)
	}
}

// GetInviteLinkPreviewHandler is GET /api/v1/invite-links/:code — public,
// unauthenticated (§3), so the join page can render before sign-in. Rate
// limited by InviteLinkPreviewRateLimitMiddleware, mounted at the route
// itself (cmd/server/main.go), not here.
func GetInviteLinkPreviewHandler(db *database.Client, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		code, ok := RequireParam(c, "code")
		if !ok {
			return
		}

		link, err := db.GetInviteLinkByCode(c.Request.Context(), code, cfg.InviteLinkHMACKey)
		if errors.Is(err, database.ErrInviteLinkNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "Invite link not found."})
			return
		}
		if err != nil {
			slog.Error("get invite link preview failed", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Something went wrong. Try again in a moment."})
			return
		}

		now := time.Now()
		switch {
		case !link.IsActive:
			c.JSON(http.StatusGone, gin.H{"error": "This invite link is no longer valid.", "reason": "revoked"})
			return
		case link.ExpiresAt.Before(now):
			c.JSON(http.StatusGone, gin.H{"error": "This invite link has expired.", "reason": "expired"})
			return
		case link.MaxUses != nil && link.UseCount >= *link.MaxUses:
			c.JSON(http.StatusGone, gin.H{"error": "This invite link has reached its use limit.", "reason": "exhausted"})
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"organization_name": link.OrganizationName,
			"organization_id":   link.OrganizationID,
			"role":              link.Role,
			"name":              link.Name,
			"metadata":          link.Metadata,
		})
	}
}

// AcceptInviteLinkHandler is POST /api/v1/invite-links/:code/accept — any
// signed-in person (§3). Serialisable accept (database.AcceptInviteLink);
// on success, audits member_added and pushes the team's full membership to
// Iris — exactly the consequence every other membership-changing route in
// this phase produces (organization_members.go, organization_transfer_route.go).
// Then it tells the team's other owners and admins (announceMemberJoined, copy round 18).
func AcceptInviteLinkHandler(db *database.Client, cfg *config.Config, memberSync MembershipPusher) gin.HandlerFunc {
	return func(c *gin.Context) {
		code, ok := RequireParam(c, "code")
		if !ok {
			return
		}
		userID, ok := requireUserID(c)
		if !ok {
			return
		}

		link, err := db.AcceptInviteLink(c.Request.Context(), code, userID, cfg.InviteLinkHMACKey)
		switch {
		case errors.Is(err, database.ErrInviteLinkNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": "Invite link not found."})
			return
		case errors.Is(err, database.ErrInviteLinkRevoked):
			c.JSON(http.StatusGone, gin.H{"error": "This invite link has been revoked.", "reason": "revoked"})
			return
		case errors.Is(err, database.ErrInviteLinkExpired):
			c.JSON(http.StatusGone, gin.H{"error": "This invite link has expired.", "reason": "expired"})
			return
		case errors.Is(err, database.ErrInviteLinkExhausted):
			c.JSON(http.StatusGone, gin.H{"error": "This invite link has reached its use limit.", "reason": "exhausted"})
			return
		case errors.Is(err, database.ErrUserErased):
			c.JSON(http.StatusForbidden, gin.H{"error": accountDeletedMessage, "code": "ACCOUNT_DELETED"})
			return
		case errors.Is(err, database.ErrAlreadyOrgMember):
			c.JSON(http.StatusConflict, gin.H{"error": "You're already on this team."})
			return
		case err != nil:
			slog.Error("accept invite link failed", "error", err, "user_id", userID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not accept this. Try again in a moment."})
			return
		}

		pushOrgMembershipToIris(c, memberSync, link.OrganizationID)
		if err := db.InsertAuditLog(c.Request.Context(), link.OrganizationID, &userID, nil, "member_added", "member", map[string]string{
			"user_id": userID,
			"via":     "invite_link",
		}); err != nil {
			slog.Error("audit log write failed", "error", err, "action", "member_added", "orgID", link.OrganizationID)
		}
		// The owners and admins hear that someone joined (copy round 18): a link can be forwarded. Detached from the
		// request, so a client that leaves at once still gets its team told.
		announceMemberJoined(context.WithoutCancel(c.Request.Context()), db, link.OrganizationID, userID, link.Role, time.Now())

		c.JSON(http.StatusOK, gin.H{
			"organization_id": link.OrganizationID,
			"metadata":        link.Metadata,
		})
	}
}

// ---------------------------------------------------------------------------
// Public preview rate limit (§3): 20/min per SHA-256(client IP), fixed 60s
// window. Reuses pulse-backend's OWN limiter primitives — atomicIncrScript
// and memFallback, both package vars declared in middleware.go — rather than
// a second Lua script or a second Redis-down fallback. Deliberately plain
// SHA-256, not privacy.HashIdentifier's HMAC: this key exists only to bucket
// a counter for a minute, never stored or compared across requests, so there
// is nothing here for a pseudonymization key to protect.
// ---------------------------------------------------------------------------

const (
	inviteLinkPreviewRateLimit  = 20
	inviteLinkPreviewRateWindow = time.Minute
)

// InviteLinkPreviewRateLimitMiddleware gates GET /api/v1/invite-links/:code.
func InviteLinkPreviewRateLimitMiddleware(rdb *redis.Client) gin.HandlerFunc {
	if rdb == nil {
		slog.Warn("redis client not available, invite link preview rate limiting disabled")
		return func(c *gin.Context) { c.Next() }
	}

	return func(c *gin.Context) {
		ipHash := sha256.Sum256([]byte(getClientIP(c)))
		key := "pulse:ratelimit:invite_link_preview:" + hex.EncodeToString(ipHash[:])

		result, err := atomicIncrScript.Run(c.Request.Context(), rdb, []string{key}, int(inviteLinkPreviewRateWindow.Seconds())).Int64()
		if err != nil {
			slog.Error("redis error in invite link preview rate limiter, using in-memory fallback", "error", err)
			if !memFallback.Check(key, inviteLinkPreviewRateLimit) {
				retryAfter := int(inviteLinkPreviewRateWindow.Seconds())
				c.Header("Retry-After", strconv.Itoa(retryAfter))
				apierror.RateLimitExceeded(retryAfter).Abort(c)
				return
			}
			c.Next()
			return
		}

		if result > inviteLinkPreviewRateLimit {
			retryAfter := int(inviteLinkPreviewRateWindow.Seconds())
			c.Header("Retry-After", strconv.Itoa(retryAfter))
			apierror.RateLimitExceeded(retryAfter).Abort(c)
			return
		}
		c.Next()
	}
}
