package api

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/gin-gonic/gin"
)

// The §7.3 proxy: the preferences handlers (notifications_preferences.go) call
// Iris's internal API server-side, and the subject is ALWAYS (ciphera_user, the
// session's userID) — resolved from pulse's own auth middleware, never from
// client input. Pulse notifications are email-only since 20-10-2026: the six
// in-app inbox routes that used to live here (list, read, unread, read-all,
// dismiss, deliveries) were deleted with the bell, and Iris keeps writing the
// receipts until its own in-app leg is retired.
//
// 🔴 ERROR SURFACING (§7.4): Iris unreachable/5xx ⇒ 503
// {"error":"notifications_unavailable"} — NEVER a fabricated answer. No cache
// headers, no server-side copy.

const errNotificationsUnavailable = "notifications_unavailable"

// proxyFail maps an Iris client error onto the §7.4 contract. Returns true
// when it wrote a response.
func proxyFail(c *gin.Context, op string, err error) bool {
	if err == nil {
		return false
	}
	var apiErr *messaging.APIError
	if errors.As(err, &apiErr) {
		if apiErr.Code() == "category_unknown" {
			c.JSON(http.StatusBadRequest, gin.H{"error": apiErr.Message(), "terminal": true})
			return true
		}
		if apiErr.Status >= 400 && apiErr.Status < 500 {
			// Iris's taxonomy passes through, `terminal` included, so the FE
			// retry affordance can be honest (§7.4).
			c.JSON(apiErr.Status, gin.H{"error": apiErr.Message(), "terminal": apiErr.Terminal()})
			return true
		}
	}
	slog.Error("notifications proxy: iris call failed", "op", op, "error", err)
	c.JSON(http.StatusServiceUnavailable, gin.H{"error": errNotificationsUnavailable})
	return true
}

// requireUserID extracts the JWT-derived userID from the gin context.
func requireUserID(c *gin.Context) (string, bool) {
	v, ok := c.Get("userID")
	if !ok || v == nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Not authenticated"})
		return "", false
	}
	s, _ := v.(string)
	if s == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid user context"})
		return "", false
	}
	return s, true
}
