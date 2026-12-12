package api

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
)

const MaxGoalNameLen = 255

// * verifySiteOwnership returns the site if the authenticated user's org owns it.
// * On failure it writes an appropriate JSON error to the context and returns nil.
//
// It takes the SiteAccessStore interface (only GetSiteByID is used) so the same
// member-strict check covers handlers that hold a narrower store than *database.Client
// (e.g. journeys). A cross-organisation caller gets 403 — this is the check the
// dashboard read path uses in place of verifySiteAccess for everything that is NOT one
// of the four anonymous share endpoints, closing the is_public cross-tenant read.
func verifySiteOwnership(c *gin.Context, db SiteAccessStore, siteID string) *database.Site {
	// * On the public share surface the gate (public_share.go) has already admitted the site and the page;
	// * the member check below can never pass there, and is not asked. Anywhere else this changes nothing.
	if IsPublicSurface(c) {
		return publicShareSite(c, siteID)
	}
	site, err := db.GetSiteByID(c.Request.Context(), siteID)
	if err != nil {
		slog.Error("failed to get site for ownership check", "error", err, "siteID", siteID)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get site"})
		return nil
	}
	if site == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Site not found"})
		return nil
	}
	orgID, hasOrg := c.Get("organizationID")
	orgIDStr, ok := orgID.(string)
	if !hasOrg || !ok || orgIDStr == "" {
		respondOrgRequired(c)
		return nil
	}
	if site.OrganizationID == nil || *site.OrganizationID != orgIDStr {
		c.JSON(http.StatusForbidden, gin.H{"error": "Access denied"})
		return nil
	}
	// * Access was granted by organisation membership. Downstream read gates
	// * (filter refusal, the fixed windows) key off this: a member read is full-fidelity.
	markSiteMember(c, true)
	return site
}

// * ListGoalsHandler lists goals for a site
func ListGoalsHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		if verifySiteOwnership(c, db, siteID) == nil {
			return
		}
		goals, err := db.GetGoalsBySiteID(c.Request.Context(), siteID)
		if err != nil {
			slog.Error("failed to list goals", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to list goals"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"goals": goals})
	}
}

// * CreateGoalRequest represents a create goal request
type CreateGoalRequest struct {
	Name      string `json:"name" binding:"required"`
	EventName string `json:"event_name" binding:"required"`
}

// * CreateGoalHandler creates a new goal
func CreateGoalHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		if verifySiteOwnership(c, db, siteID) == nil {
			return
		}
		var req CreateGoalRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "Invalid request body")
			return
		}
		req.EventName = strings.TrimSpace(strings.ToLower(req.EventName))
		if req.EventName == "" {
			BadRequest(c, "event_name is required")
			return
		}
		if msg := MaxLength(req.Name, MaxGoalNameLen, "name"); msg != "" {
			BadRequest(c, msg)
			return
		}
		if msg := EventNameValid(req.EventName); msg != "" {
			BadRequest(c, msg)
			return
		}
		if req.EventName == "pageview" {
			BadRequest(c, "event_name 'pageview' is reserved and cannot be used for goals")
			return
		}
		goal, err := db.CreateGoal(c.Request.Context(), siteID, req.Name, req.EventName)
		if err != nil {
			var pqErr *pq.Error
			if errors.As(err, &pqErr) && pqErr.Code == "23505" {
				BadRequest(c, "A goal with this event name already exists")
				return
			}
			slog.Error("failed to create goal", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to create goal"})
			return
		}
		writeGoalAudit(c, db, "goal_created", siteID, goal.ID, goal.Name)
		c.JSON(http.StatusCreated, goal)
	}
}

// * writeGoalAudit appends a best-effort org_audit_log row for a goal
// * mutation — the Workspace audit tab has carried display labels for these
// * action types since it shipped, but nothing ever wrote the rows.
func writeGoalAudit(c *gin.Context, db *database.Client, action, siteID, goalID, name string) {
	orgID, _ := c.Get("organizationID")
	orgIDStr, _ := orgID.(string)
	if orgIDStr == "" {
		return
	}
	var actorPtr *string
	if uid, ok := c.Get("userID"); ok {
		if uidStr, ok := uid.(string); ok && uidStr != "" {
			actorPtr = &uidStr
		}
	}
	payload := map[string]string{"site_id": siteID, "goal_id": goalID, "name": name}
	if err := db.InsertAuditLog(c.Request.Context(), orgIDStr, actorPtr, nil, action, "goal", payload); err != nil {
		slog.Error("audit log write failed", "error", err, "action", action, "orgID", orgIDStr)
	}
}

// * UpdateGoalRequest represents an update goal request
type UpdateGoalRequest struct {
	Name      string `json:"name" binding:"required"`
	EventName string `json:"event_name" binding:"required"`
}

// * UpdateGoalHandler updates a goal
func UpdateGoalHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		goalID, ok := RequireUUIDParam(c, "goalId")
		if !ok {
			return
		}
		if verifySiteOwnership(c, db, siteID) == nil {
			return
		}
		var req UpdateGoalRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "Invalid request body")
			return
		}
		req.EventName = strings.TrimSpace(strings.ToLower(req.EventName))
		if req.EventName == "" {
			BadRequest(c, "event_name is required")
			return
		}
		if msg := MaxLength(req.Name, MaxGoalNameLen, "name"); msg != "" {
			BadRequest(c, msg)
			return
		}
		if msg := EventNameValid(req.EventName); msg != "" {
			BadRequest(c, msg)
			return
		}
		if req.EventName == "pageview" {
			BadRequest(c, "event_name 'pageview' is reserved and cannot be used for goals")
			return
		}
		goal, err := db.UpdateGoal(c.Request.Context(), goalID, siteID, req.Name, req.EventName)
		if err != nil {
			var pqErr *pq.Error
			if errors.As(err, &pqErr) && pqErr.Code == "23505" {
				BadRequest(c, "A goal with this event name already exists")
				return
			}
			if err.Error() == "goal not found" {
				c.JSON(http.StatusNotFound, gin.H{"error": "Goal not found"})
				return
			}
			slog.Error("failed to update goal", "error", err, "siteID", siteID, "goalID", goalID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to update goal"})
			return
		}
		writeGoalAudit(c, db, "goal_updated", siteID, goal.ID, goal.Name)
		c.JSON(http.StatusOK, goal)
	}
}

// * DeleteGoalHandler deletes a goal
func DeleteGoalHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		goalID, ok := RequireUUIDParam(c, "goalId")
		if !ok {
			return
		}
		if verifySiteOwnership(c, db, siteID) == nil {
			return
		}
		if err := db.DeleteGoal(c.Request.Context(), goalID, siteID); err != nil {
			if err.Error() == "goal not found" {
				c.JSON(http.StatusNotFound, gin.H{"error": "Goal not found"})
				return
			}
			slog.Error("failed to delete goal", "error", err, "siteID", siteID, "goalID", goalID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to delete goal"})
			return
		}
		// * The deleted row's name is gone (GetGoalByID was removed in D4 for
		// * having zero callers — not worth resurrecting for a payload field);
		// * the audit row identifies the goal by id.
		writeGoalAudit(c, db, "goal_deleted", siteID, goalID, "")
		c.Status(http.StatusNoContent)
	}
}

// * GetOnboardingStatusHandler answers the org-wide onboarding facts the
// * Getting Started checklist needs but per-site endpoints cannot answer
// * without N requests from an every-page hook (WS2.4b, decision
// * 25-08-2026: backend aggregate over frontend N-fetches).
func GetOnboardingStatusHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID, hasOrg := c.Get("organizationID")
		orgIDStr, ok := orgID.(string)
		if !hasOrg || !ok || orgIDStr == "" {
			respondOrgRequired(c)
			return
		}
		hasGoal, err := db.OrgHasGoal(c.Request.Context(), orgIDStr)
		if err != nil {
			slog.Error("failed to load onboarding status", "error", err, "orgID", orgIDStr)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load onboarding status"})
			return
		}
		// * has_invite: an invite link somebody could still join with. Additive; a frontend that predates it ignores it.
		hasInvite, err := db.OrgHasUsableInviteLink(c.Request.Context(), orgIDStr)
		if err != nil {
			slog.Error("failed to load onboarding status", "error", err, "orgID", orgIDStr)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load onboarding status"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"has_goal": hasGoal, "has_invite": hasInvite})
	}
}
