package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/alerts"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// PULSE-92 Phase 5 (an internal note
// §3): the session-authenticated team-write routes. Mounted under
// AuthMiddleware → RequireAuth → CSRFMiddleware (writes) →
// RequireJSONContentType (bodies) — NOT ResolveTeam/RequireTeam, because these
// routes name the team in the PATH (the header's team may differ from the
// path's, e.g. a member acting on a team they are not currently switched
// into). Authorisation is the caller's role row in organization_members for
// the PATH team, read fresh inside each handler; a non-member gets 404
// (never revealing whether the team exists) except where the table in §3
// says otherwise.
//
// Wording follows PULSE-69 rule A: no "organization"/"workspace" word in any
// customer-reachable sentence (TestNoOrganizationOrWorkspaceWordingOutsideAllowlist
// enforces this at build time), and "team" only on a surface that needs a
// second person to exist at all (remove-member, leave, transfer) — every
// route here that a person acting ALONE can reach (create, rename, delete,
// complete-onboarding, read) says neither word.

// notFoundMessage is what a non-member gets from every route below that must
// not reveal whether a team exists at all.
const notFoundMessage = "Not found."

// orgMemberRoleReader is the one read requireOrgMembership makes. Narrow so a
// handler built on it can be tested without Postgres; *database.Client
// satisfies it.
type orgMemberRoleReader interface {
	GetOrgMemberRoleSlug(ctx context.Context, orgID, userID string) (slug string, exists bool, err error)
}

// requireOrgMembership reads the caller's role for orgID, answering 404
// (never revealing existence to a non-member) when there is no membership
// row, or 500 on a read failure. Every route below calls this before doing
// anything else authorisation-sensitive.
func requireOrgMembership(c *gin.Context, db orgMemberRoleReader, orgID, userID string) (roleSlug string, ok bool) {
	slug, exists, err := db.GetOrgMemberRoleSlug(c.Request.Context(), orgID, userID)
	if err != nil {
		slog.Error("team membership role lookup failed", "org_id", orgID, "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Something went wrong. Try again in a moment."})
		return "", false
	}
	if !exists {
		c.JSON(http.StatusNotFound, gin.H{"error": notFoundMessage})
		return "", false
	}
	return slug, true
}

// isOwnerOrAdmin reports whether slug is one of the two roles §3's
// rename/complete-onboarding/member-management routes gate on.
func isOwnerOrAdmin(slug string) bool { return slug == "owner" || slug == "admin" }

// sanitizeTeamName strips CR, LF and NUL — the same SMTP-header-injection
// defence ciphera-id's sanitizeOrgName applies, ported unchanged (§3's create
// and rename rows both name it explicitly).
func sanitizeTeamName(name string) string {
	return strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' || r == 0 {
			return -1
		}
		return r
	}, name)
}

// teamSlugFormat is ID's own regex (§3): lowercase letters, digits and
// hyphens, 3 to 30 characters.
var teamSlugFormat = regexp.MustCompile(`^[a-z0-9-]{3,30}$`)

// createOrganizationRequest is the body of a team's creation.
type createOrganizationRequest struct {
	Name string `json:"name" binding:"required"`
	Slug string `json:"slug" binding:"required"`
}

// renameOrganizationRequest is the body of a rename. The slug is optional: the team's address is internal (unique,
// never in a URL; the audit log and Warden read it), so the Team page sends the name alone and the stored slug stays.
// One that is sent, by an older client, is validated and saved as before.
type renameOrganizationRequest struct {
	Name string  `json:"name" binding:"required"`
	Slug *string `json:"slug"`
}

// validateTeamName enforces §3's name rule (2-50 characters after sanitizing) and returns the sanitized name. Writes
// its own 400 response and returns ok=false on failure.
func validateTeamName(c *gin.Context, name string) (sanitized string, ok bool) {
	sanitized = sanitizeTeamName(name)
	if len(sanitized) < 2 || len(sanitized) > 50 {
		BadRequest(c, "Name must be between 2 and 50 characters.")
		return "", false
	}
	return sanitized, true
}

// validateTeamSlug enforces §3's slug format. Writes its own 400 response and returns false on failure.
func validateTeamSlug(c *gin.Context, slug string) bool {
	if !teamSlugFormat.MatchString(slug) {
		BadRequest(c, "Use lowercase letters, numbers and hyphens only, 3 to 30 characters.")
		return false
	}
	return true
}

// validateTeamNameAndSlug enforces §3's create validation (name 2-50 after sanitizing, slug format) and returns the
// sanitized name. Writes its own 400 response and returns ok=false on failure.
func validateTeamNameAndSlug(c *gin.Context, name, slug string) (sanitized string, ok bool) {
	sanitized, ok = validateTeamName(c, name)
	if !ok || !validateTeamSlug(c, slug) {
		return "", false
	}
	return sanitized, true
}

// setupFlowBeta is the setup flow's beta (internal/features/betas.json, "New setup screens"). While
// it is a beta, a new team copies its creator's beta switch only when the setup flow is on for the
// creator's team (R68 is built with the new-team path, ruling R66).
const setupFlowBeta = "setup-flow"

// creatorsTeam is the team the caller is in, from X-Pulse-Team, read the way ResolveTeam reads it
// (this group mounts no ResolveTeam: a create names no team in its path): trimmed, parsed, and in
// canonical lower-case form; "" when the header is absent or is not a uuid. It is a CLAIM: nothing
// here checks membership, so its only use is CreateOrganizationWithOwnerFrom, which reads the team
// through the caller's own membership row and copies nothing without one.
func creatorsTeam(c *gin.Context) string {
	raw := strings.TrimSpace(c.GetHeader("X-Pulse-Team"))
	if raw == "" {
		return ""
	}
	parsed, err := uuid.Parse(raw)
	if err != nil {
		return ""
	}
	return parsed.String()
}

// CreateOrganizationHandler is POST /api/v1/organizations — any signed-in
// person may create a team (§3).
//
// R68 (04-12-2026): a team created by someone whose current team has beta features on
// starts with them on too, every beta as the creator's team has them. The creator's team is the
// X-Pulse-Team the app sends with every call (creatorsTeam); the switch is copied in the
// creation's own transaction, so a team never exists without it, and only when the setup flow's
// beta is on for the creator's team (setupFlowBeta). The new team then joins this replica's
// opt-in set at once and the bus tells the other replicas, so the setup screens that follow
// "Create team" are the new ones whichever replica answers.
func CreateOrganizationHandler(db *database.Client, cfg *config.Config, memberSync MembershipPusher, optIns *features.OptIns, flags features.Flags, bus *features.OptInBus) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, ok := requireUserID(c)
		if !ok {
			return
		}
		var req createOrganizationRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "Name and address are required.")
			return
		}
		name, ok := validateTeamNameAndSlug(c, req.Name, req.Slug)
		if !ok {
			return
		}

		var org *database.Organization
		var err error
		fromTeam := creatorsTeam(c)
		if fromTeam != "" && flags != nil && flags.Enabled(setupFlowBeta, features.Subject{UserID: userID, OrganizationID: fromTeam}) {
			org, err = db.CreateOrganizationWithOwnerFrom(c.Request.Context(), name, req.Slug, userID, fromTeam)
		} else {
			org, err = db.CreateOrganizationWithOwner(c.Request.Context(), name, req.Slug, userID)
		}
		if errors.Is(err, database.ErrUserErased) {
			c.JSON(http.StatusForbidden, gin.H{"error": accountDeletedMessage, "code": "ACCOUNT_DELETED"})
			return
		}
		if errors.Is(err, database.ErrSlugTaken) {
			c.JSON(http.StatusConflict, gin.H{"error": "That address is already taken."})
			return
		}
		if err != nil {
			slog.Error("create team failed", "error", err, "user_id", userID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not create this. Try again in a moment."})
			return
		}

		pushOrgMembershipToIris(c, memberSync, org.ID)
		if err := db.InsertAuditLog(c.Request.Context(), org.ID, &userID, nil, "org_created", "organization", map[string]string{
			"name": org.Name, "slug": org.Slug,
		}); err != nil {
			slog.Error("audit log write failed", "error", err, "action", "org_created", "orgID", org.ID)
		}
		if org.BetaFeaturesEnabled {
			optIns.Set(org.ID, true)
			bus.Announce(c.Request.Context())
			// * Flat, as the Settings switch's row is (from, to), so the Activity tab lists it; `via` says
			// * why a team that nobody switched started on. The creator's team is not in the payload: the
			// * new team's other members may not belong to it.
			if err := db.InsertAuditLog(c.Request.Context(), org.ID, &userID, nil, "org_beta_features_changed", "organization", map[string]interface{}{
				"from": false,
				"to":   true,
				"via":  "team_created",
			}); err != nil {
				slog.Error("audit log write failed", "error", err, "action", "org_beta_features_changed", "orgID", org.ID)
			}
			slog.Info("new team starts with beta features on, as its creator's team", "org_id", org.ID, "from_team", fromTeam)
		}
		c.JSON(http.StatusCreated, org)
	}
}

// organizationsListItem mirrors id-backend's own shape (§3): every field
// GetUserOrganizations returned, so the frontend's types do not change.
type organizationsListItem struct {
	OrganizationID   string     `json:"organization_id"`
	UserID           string     `json:"user_id"`
	Role             string     `json:"role"`
	JoinedAt         time.Time  `json:"joined_at"`
	LastActiveAt     *time.Time `json:"last_active_at"`
	OrganizationName *string    `json:"organization_name"`
	OrganizationSlug *string    `json:"organization_slug"`
}

// ListMyOrganizationsHandler is GET /api/v1/organizations — a read.
func ListMyOrganizationsHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, ok := requireUserID(c)
		if !ok {
			return
		}
		rows, err := db.ListUserOrganizations(c.Request.Context(), userID)
		if err != nil {
			slog.Error("list teams failed", "error", err, "user_id", userID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load this. Try again in a moment."})
			return
		}
		out := make([]organizationsListItem, 0, len(rows))
		for _, r := range rows {
			out = append(out, organizationsListItem{
				OrganizationID:   r.OrganizationID,
				UserID:           r.UserID,
				Role:             r.Role,
				JoinedAt:         r.JoinedAt,
				LastActiveAt:     r.LastActiveAt,
				OrganizationName: r.OrganizationName,
				OrganizationSlug: r.OrganizationSlug,
			})
		}
		c.JSON(http.StatusOK, gin.H{"organizations": out})
	}
}

// ensureDefaultAttempts bounds the slug-collision retry (§3: "up to 5 draws
// of the calm name"; each attempt draws a new free name and slug). A package
// var, not an inline constant, so a test can shrink it — the same shape
// id-backend's own ensureDefaultOrgAttempts uses.
var ensureDefaultAttempts = 5

// EnsureDefaultOrganizationHandler is POST /api/v1/organizations/ensure-default
// (§3, §5): idempotent per-user provisioning, guarded by a per-user advisory
// lock so two racing callers cannot both create a team for the same person.
func EnsureDefaultOrganizationHandler(db *database.Client, cfg *config.Config, memberSync MembershipPusher) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, ok := requireUserID(c)
		if !ok {
			return
		}
		ctx := c.Request.Context()

		lock, err := db.LockUserOrgProvisioning(ctx, userID)
		if err != nil {
			slog.Error("ensure-default: could not take the per-user lock", "user_id", userID, "error", err)
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not finish setting up. Try again in a moment."})
			return
		}
		defer lock.Unlock()

		teams, err := db.ListUserTeams(ctx, userID)
		if err != nil {
			slog.Error("ensure-default: list teams failed", "user_id", userID, "error", err)
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not finish setting up. Try again in a moment."})
			return
		}
		if defaultID := DefaultTeamID(teams); defaultID != nil {
			for _, t := range teams {
				if t.OrganizationID == *defaultID {
					c.JSON(http.StatusOK, gin.H{
						"created": false,
						"organization": gin.H{
							"id": t.OrganizationID, "name": t.Name, "slug": t.Slug,
						},
					})
					return
				}
			}
		}

		var lastErr error
		for attempt := 0; attempt < ensureDefaultAttempts; attempt++ {
			// The name is drawn inside the create's own transaction, from the
			// generated names no other team holds (database.PickCalmTeamName).
			org, repeat, err := db.CreateDefaultOrganizationWithOwner(ctx, userID)
			if err != nil {
				lastErr = err
				if errors.Is(err, database.ErrSlugTaken) {
					continue // a slug collision; draw again
				}
				if errors.Is(err, database.ErrUserErased) {
					c.JSON(http.StatusForbidden, gin.H{"error": accountDeletedMessage, "code": "ACCOUNT_DELETED"})
					return
				}
				slog.Error("ensure-default: create failed", "user_id", userID, "error", err)
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not finish setting up. Try again in a moment."})
				return
			}
			if repeat {
				// Every generated name is in use, so this team shares its name with another: the word lists in
				// internal/database/workspace_name.go need to grow.
				slog.Warn("ensure-default: every generated team name is in use; this one repeats another team's", "org_id", org.ID)
			}

			pushOrgMembershipToIris(c, memberSync, org.ID)
			if err := db.InsertAuditLog(c.Request.Context(), org.ID, &userID, nil, "org_created", "organization", map[string]string{
				"name": org.Name, "slug": org.Slug,
			}); err != nil {
				slog.Error("audit log write failed", "error", err, "action", "org_created", "orgID", org.ID)
			}
			c.JSON(http.StatusCreated, gin.H{
				"created": true,
				"organization": gin.H{
					"id": org.ID, "name": org.Name, "slug": org.Slug,
				},
			})
			return
		}

		// Every attempt collided. Vanishingly unlikely (~1.7M slug variants per
		// name) and reported honestly rather than as a generic 500.
		slog.Error("ensure-default: every slug attempt collided", "attempts", ensureDefaultAttempts, "user_id", userID, "error", lastErr)
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not finish setting up. Try again in a moment."})
	}
}

// GetOrganizationHandler is GET /api/v1/organizations/:id — a read (§3): any
// member may read it.
func GetOrganizationHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		userID, ok := requireUserID(c)
		if !ok {
			return
		}
		if _, ok := requireOrgMembership(c, db, orgID, userID); !ok {
			return
		}
		org, err := db.GetOrganizationByID(c.Request.Context(), orgID)
		if err != nil {
			slog.Error("get team failed", "error", err, "org_id", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Something went wrong. Try again in a moment."})
			return
		}
		if org == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": notFoundMessage})
			return
		}
		c.JSON(http.StatusOK, org)
	}
}

// RenameOrganizationHandler is PUT /api/v1/organizations/:id — owner or admin
// (§3). The body is {"name"}, or {"name", "slug"} from an older client: a
// slug left out keeps the stored one. Attempts the write directly and reads a
// slug collision back from it (database.ErrSlugTaken), closing ID's
// check-then-insert race. A rename is pushed to Iris's mirror like a member
// change, so the next email's workspace line carries the new name (PUL-41).
func RenameOrganizationHandler(db *database.Client, cfg *config.Config, memberSync MembershipPusher) gin.HandlerFunc {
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
			c.JSON(http.StatusForbidden, gin.H{"error": "Only the owner or admin can do this."})
			return
		}
		var req renameOrganizationRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "A name is required.")
			return
		}
		name, ok := validateTeamName(c, req.Name)
		if !ok {
			return
		}
		if req.Slug != nil && !validateTeamSlug(c, *req.Slug) {
			return
		}

		before, err := db.GetOrganizationByID(c.Request.Context(), orgID)
		if err != nil {
			slog.Error("rename: read before update failed", "error", err, "org_id", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Something went wrong. Try again in a moment."})
			return
		}
		if before == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": notFoundMessage})
			return
		}

		org, err := db.UpdateOrganization(c.Request.Context(), orgID, name, req.Slug)
		if errors.Is(err, database.ErrSlugTaken) {
			c.JSON(http.StatusConflict, gin.H{"error": "That address is already taken."})
			return
		}
		if err != nil {
			slog.Error("rename failed", "error", err, "org_id", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save this. Try again in a moment."})
			return
		}
		if org == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": notFoundMessage})
			return
		}

		if err := db.InsertAuditLog(c.Request.Context(), orgID, &userID, nil, "org_renamed", "organization", map[string]interface{}{
			"from": gin.H{"name": before.Name, "slug": before.Slug},
			"to":   gin.H{"name": org.Name, "slug": org.Slug},
		}); err != nil {
			slog.Error("audit log write failed", "error", err, "action", "org_renamed", "orgID", orgID)
		}
		if org.Name != before.Name {
			pushOrgMembershipToIris(c, memberSync, orgID)
		}
		c.JSON(http.StatusOK, org)
	}
}

// setBetaFeaturesRequest: a pointer, so a body without the field is refused rather than read as off.
type setBetaFeaturesRequest struct {
	Enabled *bool `json:"enabled"`
}

// betaFeaturesResponse is the team as it now is, plus the features on for the caller in it as THIS
// replica evaluates them (GET /api/v1/me's teams[].features, the same evaluation). This replica has
// just updated its copy of the opted-in teams; the other may take up to 15 s to follow, so the
// dashboard puts this list in its /me cache instead of re-reading /me from either.
type betaFeaturesResponse struct {
	database.Organization
	Features []string `json:"features"`
}

// SetBetaFeaturesHandler is PUT /api/v1/organizations/:id/beta-features — owner or admin, as the
// rename. It switches the team's beta features on or off (Settings → Team → Beta): every beta flag's
// opt-in strategy reaches the teams that did, through the betaFeatures field (internal/features,
// ruling 02-11-2026). This replica's copy of those teams follows at once; the other replica's
// at its next refresh, within 15 s. A change writes one audit row; a request that changes nothing
// writes none.
func SetBetaFeaturesHandler(db *database.Client, optIns *features.OptIns, flags features.Flags, bus *features.OptInBus) gin.HandlerFunc {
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
			c.JSON(http.StatusForbidden, gin.H{"error": "Only the owner or admin can do this."})
			return
		}
		var req setBetaFeaturesRequest
		if err := c.ShouldBindJSON(&req); err != nil || req.Enabled == nil {
			BadRequest(c, "Say whether beta features are on or off.")
			return
		}

		before, err := db.GetOrganizationByID(c.Request.Context(), orgID)
		if err != nil {
			slog.Error("beta features: read before update failed", "error", err, "org_id", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Something went wrong. Try again in a moment."})
			return
		}
		if before == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": notFoundMessage})
			return
		}

		org, err := db.SetBetaFeatures(c.Request.Context(), orgID, *req.Enabled)
		if err != nil {
			slog.Error("beta features: update failed", "error", err, "org_id", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save this. Try again in a moment."})
			return
		}
		if org == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": notFoundMessage})
			return
		}
		optIns.Set(orgID, org.BetaFeaturesEnabled)
		// * After the write is committed: every replica re-reads the set now, not at its next refresh.
		bus.Announce(c.Request.Context())

		if before.BetaFeaturesEnabled != org.BetaFeaturesEnabled {
			if err := db.InsertAuditLog(c.Request.Context(), orgID, &userID, nil, "org_beta_features_changed", "organization", map[string]interface{}{
				"from": before.BetaFeaturesEnabled,
				"to":   org.BetaFeaturesEnabled,
			}); err != nil {
				slog.Error("audit log write failed", "error", err, "action", "org_beta_features_changed", "orgID", orgID)
			}
		}
		// After optIns.Set, so the list already reflects this switch.
		c.JSON(http.StatusOK, betaFeaturesResponse{
			Organization: *org,
			Features:     flags.EnabledFor(features.Subject{UserID: userID, OrganizationID: orgID}),
		})
	}
}

// DeleteOrganizationHandler is DELETE /api/v1/organizations/:id — owner only
// (§3). Runs the SAME cascade the legacy webhook and the erase-with-agreement
// path share (team_delete.go); its own audit row (org_deleted) is written by
// the cascade exactly once, so this handler writes no audit row of its own.
func DeleteOrganizationHandler(db *database.Client, cfg *config.Config, alerter *alerts.Alerter, messaging MessagingEraser) gin.HandlerFunc {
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
		if role != "owner" {
			c.JSON(http.StatusForbidden, gin.H{"error": "Only the owner can do this."})
			return
		}

		// The team that holds the demo site cannot be deleted (an internal note
		// §5b E8): the cascade would destroy a synthetic site whose rows only its generator writes, and the public demo
		// with it. 🔴 BEFORE the cascade's first step: it cancels a Mollie subscription and erases the team in Iris, which
		// nothing takes back. A read that fails refuses too, since the delete cannot be told safe.
		holdsDemo, err := db.OrgHoldsDemoSite(c.Request.Context(), orgID)
		if err != nil {
			slog.Error("team delete: could not tell whether the team holds the demo site; refusing the delete", "error", err, "org_id", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Something went wrong. Try again in a moment."})
			return
		}
		if holdsDemo {
			c.JSON(http.StatusForbidden, gin.H{"error": "This team holds the demo site and cannot be deleted"})
			return
		}

		deps := TeamDeleteDeps{DB: db, Cfg: cfg, Alerter: alerter, Messaging: messaging}
		if _, err := DeleteTeamCascade(c.Request.Context(), deps, orgID, TeamDeleteOpts{}); err != nil {
			tderr, _ := AsTeamDeleteError(err)
			if tderr == nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
			c.JSON(http.StatusInternalServerError, gin.H{"error": tderr.Message})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	}
}

// CompleteOnboardingHandler is POST /api/v1/organizations/:id/complete-onboarding
// — owner only (§3). Idempotent: only writes the audit row when the stamp
// actually changed (a repeat call is a silent no-op, matching CompleteOrganizationOnboarding's
// own WHERE onboarding_completed_at IS NULL).
func CompleteOnboardingHandler(db *database.Client, cfg *config.Config) gin.HandlerFunc {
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
		if role != "owner" {
			c.JSON(http.StatusForbidden, gin.H{"error": "Only the owner can do this."})
			return
		}

		before, err := db.GetOrganizationByID(c.Request.Context(), orgID)
		if err != nil {
			slog.Error("complete onboarding: read failed", "error", err, "org_id", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Something went wrong. Try again in a moment."})
			return
		}
		if before == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": notFoundMessage})
			return
		}
		changed := before.OnboardingCompletedAt == nil

		if err := db.CompleteOrganizationOnboarding(c.Request.Context(), orgID); err != nil {
			slog.Error("complete onboarding failed", "error", err, "org_id", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save this. Try again in a moment."})
			return
		}

		after, err := db.GetOrganizationByID(c.Request.Context(), orgID)
		if err != nil || after == nil {
			slog.Error("complete onboarding: read after update failed", "error", err, "org_id", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Something went wrong. Try again in a moment."})
			return
		}

		if changed {
			if err := db.InsertAuditLog(c.Request.Context(), orgID, &userID, nil, "onboarding_completed", "organization", nil); err != nil {
				slog.Error("audit log write failed", "error", err, "action", "onboarding_completed", "orgID", orgID)
			}
		}
		c.JSON(http.StatusOK, after)
	}
}

// orgSetupStore is what CompleteSetupHandler reads and writes. Narrow so the handler is tested without Postgres;
// *database.Client satisfies it.
type orgSetupStore interface {
	orgMemberRoleReader
	CompleteOrganizationSetup(ctx context.Context, orgID string) (found bool, err error)
}

// CompleteSetupHandler is POST /api/v1/organizations/:id/complete-setup (ruling R146, 07-12-2026): the team's owner
// passed the setup's plan step, by continuing for free or by leaving the sheet through its "Go to the dashboard" link,
// so the step never shows again on any device (a confirmed first payment records the same, in the payment webhook's
// activation). Owner only, the check complete-onboarding makes: 404 to a non-member (never revealing whether the team
// exists), 403 to every other role. Idempotent: a repeat answers 204 again and keeps the first stamp
// (database.CompleteOrganizationSetup). No body: GET /api/v1/me publishes the stamp as teams[].setup_completed_at. No
// audit row: an org_audit_log action needs its label in the dashboard's action list first (audit_actions_test.go).
func CompleteSetupHandler(db orgSetupStore) gin.HandlerFunc {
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
		if role != "owner" {
			c.JSON(http.StatusForbidden, gin.H{"error": "Only the owner can do this."})
			return
		}
		found, err := db.CompleteOrganizationSetup(c.Request.Context(), orgID)
		if err != nil {
			slog.Error("complete setup failed", "error", err, "org_id", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Something went wrong. Try again in a moment."})
			return
		}
		if !found {
			// The team was deleted between the membership read and the write.
			c.JSON(http.StatusNotFound, gin.H{"error": notFoundMessage})
			return
		}
		c.Status(http.StatusNoContent)
	}
}
