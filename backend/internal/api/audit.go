package api

import (
	"log/slog"
	"net/http"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// * InternalAuditRequest is the body for POST /internal/audit (called by ciphera-id)
type InternalAuditRequest struct {
	OrgID        string                 `json:"org_id" binding:"required"`
	ActorID      string                 `json:"actor_id"`
	ActorEmail   string                 `json:"actor_email"`
	Action       string                 `json:"action" binding:"required"`
	ResourceType string                 `json:"resource_type" binding:"required"`
	Payload      map[string]interface{} `json:"payload"`
}

// * InternalAuditHandler appends an audit log entry (protected by X-Internal-Secret; used by ciphera-id)
func InternalAuditHandler(db *database.Client, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {

		var req InternalAuditRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "Invalid request body")
			return
		}

		if _, err := uuid.Parse(req.OrgID); err != nil {
			BadRequest(c, "org_id must be a valid UUID")
			return
		}

		var actorID *string
		if req.ActorID != "" {
			if _, err := uuid.Parse(req.ActorID); err != nil {
				BadRequest(c, "actor_id must be a valid UUID or empty")
				return
			}
			actorID = &req.ActorID
		}

		var actorEmail *string
		if req.ActorEmail != "" {
			actorEmail = &req.ActorEmail
		}

		var payload map[string]interface{}
		if len(req.Payload) > 0 {
			payload = req.Payload
		}

		if err := db.InsertAuditLog(c.Request.Context(), req.OrgID, actorID, actorEmail, req.Action, req.ResourceType, payload); err != nil {
			slog.Error("failed to write audit log", "error", err, "orgID", req.OrgID, "action", req.Action)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to write audit log"})
			return
		}

		c.Status(http.StatusCreated)
	}
}
