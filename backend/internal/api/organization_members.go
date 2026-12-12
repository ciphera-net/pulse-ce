package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/notifications"
	"github.com/ciphera/pulse-backend/internal/permissions"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// PULSE-92 Phase 5 (§3): member management on the session surface, with
// consequences id-backend never had (audit, Iris push, MCP grant revocation).

// ListOrganizationMembersHandler is GET /api/v1/organizations/:id/members —
// any member (§3).
//
// ⚠️ NO EMAIL, NO NAME. id-backend's own equivalent route never selected an
// email either (§6 ruling 5) — the roster has always shown "you" and "Member"
// plus an id fragment, and this route keeps that exactly.
func ListOrganizationMembersHandler(db *database.Client) gin.HandlerFunc {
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
		members, err := db.ListOrgMembersRoute(c.Request.Context(), orgID)
		if err != nil {
			slog.Error("list members failed", "error", err, "org_id", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load this. Try again in a moment."})
			return
		}
		ids := make([]string, len(members))
		for i, m := range members {
			ids[i] = m.UserID
		}
		// avatar_seeds (PUL-21): each member's stored avatar seed, for those
		// who generated one; everyone else is drawn from their user id.
		c.JSON(http.StatusOK, gin.H{"members": members, "avatar_seeds": avatarSeedsFor(c.Request.Context(), ids)})
	}
}

// RemoveOrganizationMemberHandler is DELETE /api/v1/organizations/:id/members/:userId
// — owner or admin, never self, never the owner (§3). On success: audit
// member_removed, MCP grants revoked and audited, an Iris push.
func RemoveOrganizationMemberHandler(db *database.Client, cfg *config.Config, memberSync MembershipPusher) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		targetUserID, ok := RequireUUIDParam(c, "userId")
		if !ok {
			return
		}
		callerID, ok := requireUserID(c)
		if !ok {
			return
		}
		callerRole, ok := requireOrgMembership(c, db, orgID, callerID)
		if !ok {
			return
		}
		if !isOwnerOrAdmin(callerRole) {
			c.JSON(http.StatusForbidden, gin.H{"error": "Only owners or admins can remove members."})
			return
		}
		if targetUserID == callerID {
			BadRequest(c, "You cannot remove yourself. Leave the team instead.")
			return
		}
		targetRole, targetExists, err := db.GetOrgMemberRoleSlug(c.Request.Context(), orgID, targetUserID)
		if err != nil {
			slog.Error("remove member: target role lookup failed", "error", err, "org_id", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Something went wrong. Try again in a moment."})
			return
		}
		if !targetExists {
			c.JSON(http.StatusNotFound, gin.H{"error": "Member not found."})
			return
		}
		if targetRole == "owner" {
			c.JSON(http.StatusForbidden, gin.H{"error": "The owner cannot be removed."})
			return
		}

		if err := db.DeleteOrgMember(c.Request.Context(), orgID, targetUserID); err != nil {
			slog.Error("remove member failed", "error", err, "org_id", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not remove this member. Try again in a moment."})
			return
		}

		pushOrgMembershipToIris(c, memberSync, orgID)
		if err := db.InsertAuditLog(c.Request.Context(), orgID, &callerID, nil, "member_removed", "member", map[string]string{
			"user_id": targetUserID,
		}); err != nil {
			slog.Error("audit log write failed", "error", err, "action", "member_removed", "orgID", orgID)
		}

		// * MCP design §3.8: the departed member's connected assistants stop
		// * now — best-effort, the /mcp verifier re-checks membership on every
		// * call regardless, so a failure here cannot leave access open.
		revoked, err := db.RevokeMCPGrantsForMember(c.Request.Context(), orgID, targetUserID, database.MCPRevokedMemberRemoved)
		if err != nil {
			slog.Error("revoke removed member's mcp connections failed", "error", err, "org_id", orgID)
		}
		for _, g := range revoked {
			auditGrant(c.Request.Context(), db, g, "mcp_connection_revoked", nil, map[string]any{"reason": database.MCPRevokedMemberRemoved})
			metrics.MCPGrantRevocations.WithLabelValues(database.MCPRevokedMemberRemoved).Inc()
		}

		c.Status(http.StatusNoContent)
	}
}

// The change-role route's refusals.
const (
	changeRoleOwnerOnlyMessage   = "Only the owner can change roles."
	ownerRoleUnchangeableMessage = "The owner's role cannot be changed. Transfer ownership instead."
	roleNotAssignableMessage     = "Pick Admin or Member."
	memberNotFoundMessage        = "Member not found."
)

// changeMemberRoleRequest is the body of PUT .../members/:userId/role.
type changeMemberRoleRequest struct {
	RoleID string `json:"role_id" binding:"required"`
}

// memberRoleStore is what ChangeOrganizationMemberRoleHandler needs from the
// database. Narrow so the route's rules are testable without Postgres;
// *database.Client satisfies it.
type memberRoleStore interface {
	orgMemberRoleReader
	auditLogWriter
	ChangeMemberRoleGuarded(ctx context.Context, orgID, callerID, targetUserID, roleID string) (database.MemberRoleChange, error)
	RevokeMCPGrantsForMember(ctx context.Context, orgID, userID, reason string) ([]*database.MCPGrant, error)
	CreateAndFanoutEvent(ctx context.Context, organizationID string, typ notifications.NotificationType, payload json.RawMessage,
		linkURL *string, linkLabelKey *string, opts messaging.ProduceOpts) (string, int, error)
}

// ChangeOrganizationMemberRoleHandler is PUT
// /api/v1/organizations/:id/members/:userId/role (R34) — the owner only. The
// body names the new role, {"role_id": "<uuid>"}, which must be this team's
// built-in admin or member role; the answer is the changed member in exactly
// the shape one item of GET .../members has (database.OrgMemberRoute).
//
// Refusals, in the order they are checked: a malformed id or body 400; a
// caller who is not a member 404 (as on every route here); a caller who is
// not the owner 403; the owner's own row 400, because ownership moves only
// through transfer-ownership; a target who is not a member 404; a role that
// is not this team's admin or member 400. Asking for the role the person
// already holds is a 200 that writes nothing. database.ChangeMemberRoleGuarded
// re-checks every one of these inside its transaction; the checks here are
// what give a refusal its message.
//
// On a change it writes ONE member_role_changed row (the activity log's
// "Changed member role") with the old and the new role, and, when the new role
// lacks integrations.manage, ends the person's connected assistants
// (permission_lost) as the member-removal route ends a departed member's: the
// /mcp verifier re-checks that permission on every call and would revoke them
// at their next use anyway (grantStillAuthorised), so this only makes the end
// immediate, and it is best-effort for the same reason.
//
// Deliberately NO Iris membership push (pushOrgMembershipToIris): Iris mirrors
// a team's member ids and its name, never a role (iris.MemberSync), so a role
// change alters nothing it holds; TransferOwnershipHandler does not push
// either. Since PULSE-94 Ciphera ID holds no team membership at all, so there
// is nothing to tell it. The person whose role changed is told, though:
// team_role_changed (copy round 9, N7; it lost its producer with the legacy
// membership sync and is produced here since), to them alone (announceRoleChange).
func ChangeOrganizationMemberRoleHandler(db memberRoleStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		targetParam, ok := RequireUUIDParam(c, "userId")
		if !ok {
			return
		}
		// Canonical from here on: the audit row and the comparisons below read
		// it. MustParse cannot panic: RequireUUIDParam has just parsed it.
		targetUserID := uuid.MustParse(targetParam).String()
		callerID, ok := requireUserID(c)
		if !ok {
			return
		}
		var req changeMemberRoleRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "role_id is required.")
			return
		}
		roleID, err := uuid.Parse(req.RoleID)
		if err != nil {
			BadRequest(c, "role_id must be a UUID.")
			return
		}

		ctx := c.Request.Context()
		callerRole, ok := requireOrgMembership(c, db, orgID, callerID)
		if !ok {
			return
		}
		if callerRole != "owner" {
			c.JSON(http.StatusForbidden, gin.H{"error": changeRoleOwnerOnlyMessage})
			return
		}
		if targetUserID == callerID {
			BadRequest(c, ownerRoleUnchangeableMessage)
			return
		}
		targetRole, targetExists, err := db.GetOrgMemberRoleSlug(ctx, orgID, targetUserID)
		if err != nil {
			slog.Error("change member role: target role lookup failed", "error", err, "org_id", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Something went wrong. Try again in a moment."})
			return
		}
		if !targetExists {
			c.JSON(http.StatusNotFound, gin.H{"error": memberNotFoundMessage})
			return
		}
		if targetRole == "owner" {
			BadRequest(c, ownerRoleUnchangeableMessage)
			return
		}

		change, err := db.ChangeMemberRoleGuarded(ctx, orgID, callerID, targetUserID, roleID.String())
		switch {
		case errors.Is(err, database.ErrOrgNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": notFoundMessage})
			return
		case errors.Is(err, database.ErrCallerNotOwner):
			c.JSON(http.StatusForbidden, gin.H{"error": changeRoleOwnerOnlyMessage})
			return
		case errors.Is(err, database.ErrTargetNotMember):
			c.JSON(http.StatusNotFound, gin.H{"error": memberNotFoundMessage})
			return
		case errors.Is(err, database.ErrTargetIsOwner):
			BadRequest(c, ownerRoleUnchangeableMessage)
			return
		case errors.Is(err, database.ErrRoleNotAssignable):
			BadRequest(c, roleNotAssignableMessage)
			return
		case err != nil:
			slog.Error("change member role failed", "error", err, "org_id", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not change this role. Try again in a moment."})
			return
		}

		if !change.Changed {
			c.JSON(http.StatusOK, change.Member)
			return
		}

		// The change is committed: what follows records it, so a caller who
		// hangs up now must not cancel the record along with the request.
		after := context.WithoutCancel(ctx)
		if err := db.InsertAuditLog(after, orgID, &callerID, nil, "member_role_changed", "member", map[string]string{
			"user_id": targetUserID,
			"from":    change.FromRole,
			"to":      change.ToRole,
		}); err != nil {
			slog.Error("audit log write failed", "error", err, "action", "member_role_changed", "orgID", orgID)
		}
		announceRoleChange(after, db, orgID, targetUserID, change, time.Now().UTC())

		if !slices.Contains(change.ToPermissions, string(permissions.IntegrationsManage)) {
			revoked, err := db.RevokeMCPGrantsForMember(after, orgID, targetUserID, database.MCPRevokedPermissionLost)
			if err != nil {
				slog.Error("revoke demoted member's mcp connections failed", "error", err, "org_id", orgID)
			}
			for _, g := range revoked {
				auditGrant(after, db, g, "mcp_connection_revoked", nil, map[string]any{"reason": database.MCPRevokedPermissionLost})
				metrics.MCPGrantRevocations.WithLabelValues(database.MCPRevokedPermissionLost).Inc()
			}
		}

		c.JSON(http.StatusOK, change.Member)
	}
}

// leaveBlockedMessage is exactly the sentence §3 names: the owner cannot
// leave, and the UI already disables the control — this is the enforcement,
// not the first line of defence.
const leaveBlockedMessage = "Transfer ownership to another member first."

// LeaveOrganizationHandler is POST /api/v1/organizations/:id/leave — admin or
// member; the owner is refused with a 409 (§3). Deletes the caller's own
// membership, revokes their MCP grants, writes member_left, pushes Iris.
func LeaveOrganizationHandler(db *database.Client, cfg *config.Config, memberSync MembershipPusher) gin.HandlerFunc {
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
		if role == "owner" {
			c.JSON(http.StatusConflict, gin.H{"error": leaveBlockedMessage})
			return
		}

		if err := db.DeleteOrgMember(c.Request.Context(), orgID, userID); err != nil {
			slog.Error("leave failed", "error", err, "org_id", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not leave. Try again in a moment."})
			return
		}

		pushOrgMembershipToIris(c, memberSync, orgID)
		if err := db.InsertAuditLog(c.Request.Context(), orgID, &userID, nil, "member_left", "member", map[string]string{
			"user_id": userID,
		}); err != nil {
			slog.Error("audit log write failed", "error", err, "action", "member_left", "orgID", orgID)
		}

		revoked, err := db.RevokeMCPGrantsForMember(c.Request.Context(), orgID, userID, database.MCPRevokedMemberRemoved)
		if err != nil {
			slog.Error("revoke departing member's mcp connections failed", "error", err, "org_id", orgID)
		}
		for _, g := range revoked {
			auditGrant(c.Request.Context(), db, g, "mcp_connection_revoked", nil, map[string]any{"reason": database.MCPRevokedMemberRemoved})
			metrics.MCPGrantRevocations.WithLabelValues(database.MCPRevokedMemberRemoved).Inc()
		}

		c.Status(http.StatusNoContent)
	}
}

// announceRoleChange produces team_role_changed to the member whose role changed, and to nobody else: the roles after
// and before, as ChangeMemberRoleGuarded read them inside the transaction that made the change (so two changes in a
// row each report the role they replaced), and the day in UTC. Best-effort like the audit row: the change is committed
// and a failed email must not fail it. One email per change: the key carries the change's instant.
func announceRoleChange(ctx context.Context, db memberRoleStore, orgID, userID string, change database.MemberRoleChange, now time.Time) {
	payload, err := json.Marshal(notifications.TeamRoleChangedPayload{
		UserID:       userID,
		NewRole:      change.ToRole,
		PreviousRole: change.FromRole,
		ChangedOn:    now.Format(time.DateOnly),
	})
	if err != nil {
		slog.Error("failed to marshal the role change notification", "error", err, "org_id", orgID)
		return
	}
	linkURL, linkLabel := "/settings/organization/members", "view_team"
	dedup := "team_role_changed:" + orgID + ":" + userID + ":" + strconv.FormatInt(now.UnixNano(), 10)
	if _, _, err := db.CreateAndFanoutEvent(ctx, orgID, notifications.TeamRoleChanged, payload, &linkURL, &linkLabel,
		messaging.ProduceOpts{DedupKey: dedup, Recipients: []messaging.Subject{{SubjectType: "ciphera_user", SubjectRef: userID}}}); err != nil {
		slog.Error("failed to announce a role change", "error", err, "org_id", orgID)
	}
}
