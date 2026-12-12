//go:build !community

package api

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

// PULSE-92 Phase 5 (§3, §4; ported from ciphera-id's
// internal_warden_org_transfer.go): the OPERATOR ownership-transfer route,
// reached only from Warden's admin surface (X-Internal-Secret + X-Operator-Id,
// same gate as grant-plan). Promotes an ADMIN only — never an arbitrary
// member — the ruled scope design §4.2 explains: an operator handing
// ownership to a random member would be the operator making a trust decision
// on the customer's behalf.

// adminTransferOwnershipRequest is the body Warden sends.
type adminTransferOwnershipRequest struct {
	TargetUserID string `json:"target_user_id" binding:"required"`
}

// adminTransferRefusal maps database's transfer sentinels to the three stable
// slugs Warden's frontend branches on (never the message) — id-backend's own
// transferRefusal, ported unchanged in shape.
func adminTransferRefusal(err error) (slug, message string, ok bool) {
	switch {
	case errors.Is(err, database.ErrTargetNotMember):
		return "target_not_a_member", "That account is not a member of this team.", true
	case errors.Is(err, database.ErrTargetNotAdmin):
		return "target_not_an_admin", "Ownership can only be transferred to an admin. That account is a member of this team but not an admin — or is already its owner.", true
	case errors.Is(err, database.ErrOrgHasAnotherOwner):
		return "already_has_another_owner", "This team already has another owner, so nothing is blocked and there is nothing to transfer.", true
	default:
		return "", "", false
	}
}

// AdminTransferOwnershipHandler is POST /internal/admin/orgs/:id/transfer-ownership.
// Mounted beside grant-plan/refund: RequireUUIDParam for the org id,
// adminActor resolved BEFORE the mutation, a best-effort audit row after it.
func AdminTransferOwnershipHandler(db *database.Client, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		var req adminTransferOwnershipRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "target_user_id is required")
			return
		}

		// Resolved BEFORE the mutation — an actor that cannot be resolved must
		// not produce an unattributable transfer (adminActor's own doc).
		actorID, ok := adminActor(c)
		if !ok {
			return
		}

		result, err := db.PromoteAdminToOwner(c.Request.Context(), orgID, req.TargetUserID)
		if errors.Is(err, database.ErrOrgNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "no such team"})
			return
		}
		if slug, message, ok := adminTransferRefusal(err); ok {
			c.JSON(http.StatusConflict, gin.H{
				"error":           slug,
				"message":         message,
				"organization_id": orgID,
				"target_user_id":  req.TargetUserID,
			})
			return
		}
		if err != nil {
			slog.Error("admin transfer ownership failed", "error", err, "org_id", orgID)
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "the transfer could not be completed"})
			return
		}

		if result.FilledVacancy {
			slog.Warn("🔴 ORPHAN REPAIRED: an ownerless team was given a new owner by an operator transfer",
				"org_id", orgID, "new_owner_user_id", req.TargetUserID)
		}

		if err := db.InsertAuditLog(c.Request.Context(), orgID, &actorID, nil, "ownership_transferred", "organization", map[string]interface{}{
			"from_user_id":   result.FromUserID,
			"to_user_id":     result.ToUserID,
			"filled_vacancy": result.FilledVacancy,
			"actor":          "operator",
		}); err != nil {
			slog.Error("audit log write failed", "error", err, "action", "ownership_transferred", "orgID", orgID)
		}

		c.JSON(http.StatusOK, gin.H{
			"organization_id":   orgID,
			"new_owner_user_id": result.ToUserID,
			"from_user_id":      result.FromUserID,
			"filled_vacancy":    result.FilledVacancy,
		})
	}
}
