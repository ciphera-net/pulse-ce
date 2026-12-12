package api

import (
	"context"
	stderrors "errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// PULSE-89, phase 2 of option E (an internal note
// §6(b), §7 Phase 2, and the §12 build-spec entries of 27-09-2026). Two
// middlewares replace the single claim read AuthMiddleware used to do:
//
//   - ResolveTeam decides WHICH team a request acts on: it reads
//     X-Pulse-Team, checks organization_members, and sets
//     organizationID/roleID/organizationRole itself — or leaves them unset,
//     which RequireTeam then answers.
//   - RequireTeam is the group-level gate: it 403s TEAM_REQUIRED when
//     ResolveTeam found no team for a route that needs one.
//
// Split into two, rather than one middleware, because the MCP session group
// mixes routes that need a team (approve, connected apps) with routes that
// must not (reading or denying a connect request) — §12's build spec.
//
// 🔴 PULSE-94 Phase 7: header mode is the ONLY mode. "claim" mode — reading
// org_id/role straight off the JWT — and the heal that covered a lost or
// slow ciphera-id push while ID was still the writer are both gone: Pulse has
// been the sole writer of team membership since Phase 5, and Ciphera ID
// stopped minting org_id/role claims at all in Phase 6. TEAM_RESOLUTION no
// longer exists as a flag.

// * PULSE-69 rule A applies to every message below, same as respondOrgRequired's
// * block in middleware.go: no "organization"/"workspace" word, because the
// * server cannot know whether the reader sees a team on their own or as part
// * of one. internal/api/organization_wording_guard_test.go fails the build
// * on a violation — never grow its allowlist to work around this.
const (
	teamRequiredMessage    = "Reload the page to continue."
	notATeamMemberMessage  = "You no longer have access to this. Reload the page to continue."
	teamCheckFailedMessage = "Something went wrong on our side. Try again in a moment."
	// accountDeletedMessage matches abortForTombstone's ACCOUNT_DELETED body
	// exactly (middleware.go) — one wording for the same fact, wherever it is
	// reached from.
	accountDeletedMessage = "This account has been deleted."
)

// TeamResolutionStore is the slice of the database client ResolveTeam needs —
// narrow by design, the same shape as APIKeyStore, so the middleware is
// testable without depending on every method *database.Client happens to
// have. *database.Client satisfies this today with no changes.
type TeamResolutionStore interface {
	// GetTeamMembership is the per-request membership check: found=false
	// covers both "no row" and "an erased person's row was excluded" in one
	// query.
	GetTeamMembership(ctx context.Context, orgID, userID string) (roleID, slug string, found bool, err error)
	// MembershipRefusal is asked only on a GetTeamMembership miss, to tell
	// an erased account apart from a plain non-member before answering 403.
	MembershipRefusal(ctx context.Context, userID string) error
	// TouchOrgMemberLastActive is §4.3's touch, fired the same way
	// EnsureMembership fired it before Phase 7 deleted that middleware
	// (throttled, off the request).
	TouchOrgMemberLastActive(ctx context.Context, orgID, userID string) error
}

// respondTeamCheckFailed answers a DB error fail CLOSED — a team-membership
// check that could not run must never be treated as "no team", which would
// read as NOT_A_MEMBER for somebody who really is one.
func respondTeamCheckFailed(c *gin.Context) {
	metrics.TeamResolutionTotal.WithLabelValues("error").Inc()
	c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{
		"error": teamCheckFailedMessage,
		"code":  "TEAM_CHECK_FAILED",
	})
}

// respondAccountDeleted answers the one tombstone GetTeamMembership's miss
// can still mean (PULSE-94 Phase 7: TEAM_DELETED is gone — a member row
// cannot outlive its team any more, migration 200's foreign key, so a team
// with no row is now a plain NOT_A_MEMBER, indistinguishable from never
// having existed). The code is ADDITIVE (PULSE-69's Q4 ruling, design §8) —
// the existing code-less cross-team 403 (verifySiteAccess's isOtherTeam path)
// is UNCHANGED; see the guard note on every 403 in this file.
func respondAccountDeleted(c *gin.Context) {
	metrics.TeamResolutionTotal.WithLabelValues("account_deleted").Inc()
	c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": accountDeletedMessage, "code": "ACCOUNT_DELETED"})
}

// ResolveTeam decides which team THIS request acts on.
//
// 🔴 EVERY NEW 403 HERE CARRIES A `code`. The dashboard treats a 403 WITH NO
// code as "this site is in another team" (pulse-frontend
// app/sites/[id]/SiteLayoutShell.tsx, isOtherTeam) — the existing code-less
// cross-team 403 from verifySiteAccess is untouched by this file, and every
// response this middleware writes carries one of ACCOUNT_DELETED or
// NOT_A_MEMBER so it can never be mistaken for that path.
func ResolveTeam(store TeamResolutionStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method == http.MethodOptions {
			c.Next()
			return
		}

		// * A machine principal (an API key, an MCP OAuth grant) never reads
		// * this header — its team is fixed at issuance (the key row, the
		// * grant row) and re-checked on every use by its own path. See
		// * isMachineAuthMode's own comment for why both fuses in this
		// * codebase treat these two credentials identically.
		if mode, _ := c.Get(ctxAuthMode); isMachineAuthMode(mode) {
			c.Next()
			return
		}

		userIDVal, _ := c.Get("userID")
		userID, _ := userIDVal.(string)
		if userID == "" {
			// * No authenticated person at all — RequireAuth (mounted before
			// * this on every group that carries it) already answers that; this
			// * middleware has nothing to resolve.
			c.Next()
			return
		}

		teamID := strings.TrimSpace(c.GetHeader("X-Pulse-Team"))
		if teamID == "" {
			// * No team named. Leave the context without one — RequireTeam is
			// * what decides whether that is fatal for THIS route.
			c.Next()
			return
		}
		parsedTeam, err := uuid.Parse(teamID)
		if err != nil {
			// * Malformed, same treatment as absent: never guess, never query a
			// * non-uuid value against a uuid column.
			c.Next()
			return
		}
		// * Canonical form from here on. uuid.Parse accepts upper case, braces
		// * and the urn: prefix, but every consumer downstream compares the
		// * context's organizationID as a plain string against lower-case ids
		// * read from the database (verifySiteOwnership, the site's own
		// * organization_id) — an upper-case header would set a team that
		// * matches none of its own sites.
		teamID = parsedTeam.String()

		ctx := c.Request.Context()
		roleID, slug, found, err := store.GetTeamMembership(ctx, teamID, userID)
		if err != nil {
			slog.Error("resolve-team: membership check failed", "team_id", teamID, "user_id", userID, "error", err)
			respondTeamCheckFailed(c)
			return
		}

		if found {
			c.Set("organizationID", teamID)
			c.Set(ctxRoleID, roleID)
			c.Set("organizationRole", slug)
			touchLastActiveThrottled(c, store, teamID, userID)
			metrics.TeamResolutionTotal.WithLabelValues("ok").Inc()
			c.Next()
			return
		}

		// * Not found: either the person's account is erased, or this is a
		// * plain non-member (which, since migration 200's foreign key,
		// * covers "no such team" too — a team with no row is indistinguishable
		// * from one nobody was ever a member of).
		refusal := store.MembershipRefusal(ctx, userID)
		switch {
		case stderrors.Is(refusal, database.ErrUserErased):
			respondAccountDeleted(c)
			return
		case refusal != nil:
			slog.Error("resolve-team: tombstone check failed", "team_id", teamID, "user_id", userID, "error", refusal)
			respondTeamCheckFailed(c)
			return
		}

		metrics.TeamResolutionTotal.WithLabelValues("not_a_member").Inc()
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": notATeamMemberMessage, "code": "NOT_A_MEMBER"})
	}
}

// RequireTeam is the group-level gate for routes that must not run without a
// resolved team: it 403s TEAM_REQUIRED when ResolveTeam found none.
func RequireTeam() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method == http.MethodOptions {
			c.Next()
			return
		}
		if mode, _ := c.Get(ctxAuthMode); isMachineAuthMode(mode) {
			c.Next()
			return
		}
		orgID, ok := c.Get("organizationID")
		if !ok {
			metrics.TeamResolutionTotal.WithLabelValues("team_required").Inc()
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": teamRequiredMessage, "code": "TEAM_REQUIRED"})
			return
		}
		if s, _ := orgID.(string); s == "" {
			metrics.TeamResolutionTotal.WithLabelValues("team_required").Inc()
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": teamRequiredMessage, "code": "TEAM_REQUIRED"})
			return
		}
		c.Next()
	}
}
