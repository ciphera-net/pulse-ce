package api

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/ciphera/pulse-backend/internal/accounts"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

// PULSE-92 Phase 5 (§3, §4): the CUSTOMER ownership-transfer route. The
// operator route (Warden → Pulse) is admin_org_transfer.go — the two share
// the guarded transaction (database.TransferOwnershipGuarded /
// PromoteAdminToOwner) but not this handler, because their preconditions and
// callers differ (§4.2).

// errNoAccountDirectory is the lookup error when no account service is wired.
var errNoAccountDirectory = errors.New("no account directory configured")

type transferOwnershipRequest struct {
	TargetUserID string `json:"target_user_id" binding:"required"`
}

// TransferOwnershipHandler is POST /api/v1/organizations/:id/transfer-ownership
// — owner only (§3). Unlike id-backend's customer path (which never re-checks
// its preconditions once inside the write), this one runs entirely inside
// database.TransferOwnershipGuarded's transaction (§4): the caller's role is
// re-verified there, not merely before it.
//
// dir is the account service that says whether the target account exists (Ciphera ID in Cloud). A nil dir, or one
// that is not configured, answers 503 like any broken lookup: a transfer must not guess.
func TransferOwnershipHandler(db *database.Client, cfg *config.Config, dir accounts.Directory) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		callerID, ok := requireUserID(c)
		if !ok {
			return
		}
		var req transferOwnershipRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "target_user_id is required.")
			return
		}
		if req.TargetUserID == callerID {
			BadRequest(c, "You cannot transfer ownership to yourself.")
			return
		}

		callerRole, ok := requireOrgMembership(c, db, orgID, callerID)
		if !ok {
			return
		}
		if callerRole != "owner" {
			c.JSON(http.StatusForbidden, gin.H{"error": "Only the owner can transfer ownership."})
			return
		}

		_, targetExists, err := db.GetOrgMemberRoleSlug(c.Request.Context(), orgID, req.TargetUserID)
		if err != nil {
			slog.Error("transfer ownership: target role lookup failed", "error", err, "org_id", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Something went wrong. Try again in a moment."})
			return
		}
		if !targetExists {
			c.JSON(http.StatusNotFound, gin.H{"error": "That account is not a member of this team."})
			return
		}

		// §3: "target known to Ciphera ID via the identity client's ghost
		// gate (404 if the provider says unknown; proceed on provider error?
		// no: 503, a transfer must not guess)".
		exists, err := false, errNoAccountDirectory
		if dir != nil {
			exists, err = dir.UserExists(c.Request.Context(), req.TargetUserID)
		}
		if err != nil {
			slog.Error("transfer ownership: identity existence check failed", "error", err, "org_id", orgID)
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not confirm this account. Try again in a moment."})
			return
		}
		if !exists {
			c.JSON(http.StatusNotFound, gin.H{"error": "That account is not a member of this team."})
			return
		}

		result, err := db.TransferOwnershipGuarded(c.Request.Context(), orgID, callerID, req.TargetUserID)
		switch {
		case errors.Is(err, database.ErrOrgNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": notFoundMessage})
			return
		case errors.Is(err, database.ErrTargetNotMember):
			c.JSON(http.StatusNotFound, gin.H{"error": "That account is not a member of this team."})
			return
		case errors.Is(err, database.ErrCallerNotOwner):
			c.JSON(http.StatusForbidden, gin.H{"error": "Only the owner can transfer ownership."})
			return
		case err != nil:
			slog.Error("transfer ownership: guarded transfer failed", "error", err, "org_id", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not transfer ownership. Try again in a moment."})
			return
		}

		// Takes effect on the next request — no session rotation (§3): the
		// caller's role is re-read from organization_members on every request
		// in "pulse" mode, and immediately on the caller's OWN next request
		// too, since there is no cached claim to be stale against.
		if err := db.InsertAuditLog(c.Request.Context(), orgID, &callerID, nil, "ownership_transferred", "organization", map[string]string{
			"from_user_id": result.FromUserID,
			"to_user_id":   result.ToUserID,
		}); err != nil {
			slog.Error("audit log write failed", "error", err, "action", "ownership_transferred", "orgID", orgID)
		}

		c.JSON(http.StatusOK, gin.H{"ok": true})
	}
}
