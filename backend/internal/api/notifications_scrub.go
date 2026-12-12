//go:build !community

package api

import (
	"log/slog"
	"net/http"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/iris"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// InternalScrubUserNotificationsHandler handles POST /internal/users/:user_id/scrub-notifications.
//
// This endpoint is called by ciphera-id immediately before (or after) it deletes a
// user account. It hard-deletes every notification_receipts row that belongs to the
// user, providing a belt-and-suspenders privacy guarantee on top of any ON DELETE
// CASCADE rules that may exist on the schema today or in future migrations.
//
// Authentication: X-Internal-Secret header must match INTERNAL_SECRET (same
// mechanism as /internal/audit and /internal/organizations/:id).
//
// ciphera-id integration note: add a call to this endpoint as the first step of
// the user-delete flow, before the users table row is removed. A non-2xx response
// should be logged as a warning but must NOT block the delete — receipts will
// eventually expire via the retention policy if this call fails.
func InternalScrubUserNotificationsHandler(db *database.Client, cfg *config.Config, irisClient *iris.Client) gin.HandlerFunc {
	return func(c *gin.Context) {

		userID := c.Param("user_id")
		if _, err := uuid.Parse(userID); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "user_id must be a valid UUID"})
			return
		}

		// R2: Iris IS the scrub — the legacy table is dropped (migration
		// 171). A failed hop fails the call, same as the erasure endpoint:
		// a 2xx here reads as "scrubbed" upstream and must not be a lie.
		if !irisClient.Enabled() {
			slog.Error("pre-delete notification scrub: iris client unconfigured", "user_id", userID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "scrub unavailable", "user_id": userID})
			return
		}
		n, err := irisClient.PurgeReceipts(c.Request.Context(), userID)
		if err != nil {
			slog.Warn("pre-delete notification scrub: iris hop failed", "error", err, "user_id", userID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "scrub failed", "user_id": userID})
			return
		}
		slog.Info("pre-delete notification scrub complete", "user_id", userID, "deleted", n)
		c.JSON(http.StatusOK, gin.H{"ok": true, "deleted": n})
	}
}
