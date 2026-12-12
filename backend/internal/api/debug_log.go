//go:build !community

package api

import (
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/ciphera/pulse-backend/internal/relay"
	"github.com/gin-gonic/gin"
)

const maxDebugLogBody = 64 * 1024 // 64KB

// * DebugLogHandler accepts POST body and logs it to stdout for Coolify-backed debugging.
// * Only mounted when ENABLE_DEBUG_LOG=true. Used by script.js instrumentation.
// * Request body is limited to maxDebugLogBody; larger requests receive 413.
func DebugLogHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxDebugLogBody)
		body, err := io.ReadAll(c.Request.Body)
		if err != nil {
			var maxBytesErr *http.MaxBytesError
			if errors.As(err, &maxBytesErr) {
				c.AbortWithStatus(http.StatusRequestEntityTooLarge)
				return
			}
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
		slog.Debug("pulse-debug", "body", string(body))
		c.Status(http.StatusNoContent)
	}
}

// * DebugIPHandler returns the request headers used for IP resolution, plus the edge-computed
// * headers Bunny is documented to add. Only mounted when ENABLE_DEBUG_LOG=true.
// * GET /api/v1/debug/ip
// *
// * CDN-JA4 is echoed to answer two questions that Bunny's documentation does not:
// *   1. Does the header arrive at origin at all on our current plan (docs state it is computed
// *      for every HTTPS request but say nothing about plan tier or Shield gating)?
// *   2. Does Bunny SET (overwrite) it, or pass a caller-supplied value through? Answer (2)
// *      decides whether a JA4 signal can be trusted, so it must be measured with a forged
// *      header, not assumed from the X-Bunny-Client-IP precedent.
// * Echoed verbatim so a forged value is visible as forged. This is a debug endpoint; the only
// * fingerprint it can ever reveal is the caller's own.
func DebugIPHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{
			"resolved_ip":            getClientIP(c),
			"X-Bunny-Client-IP":      c.GetHeader("X-Bunny-Client-IP"),
			"X-Real-Ip":              c.GetHeader("X-Real-Ip"),
			"X-Forwarded-For":        c.GetHeader("X-Forwarded-For"),
			"RemoteAddr":             c.Request.RemoteAddr,
			"CDN-JA4":                c.GetHeader("CDN-JA4"),
			"cdn-requestcountrycode": c.GetHeader("cdn-requestcountrycode"),
		})
	}
}

// * SendTestEmailHandler sends a test email to the given address. Only mounted when ENABLE_DEBUG_LOG=true.
// * POST /api/v1/debug/send-test-email with JSON body: {"to": "you@example.com", "body": "optional custom text"}
func SendTestEmailHandler(relayClient *relay.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		if relayClient == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "relay client not configured"})
			return
		}
		var req struct {
			To   string `json:"to"`
			Body string `json:"body"`
		}
		if err := c.ShouldBindJSON(&req); err != nil || req.To == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "to email is required"})
			return
		}
		data := map[string]interface{}{}
		if req.Body != "" {
			data["body"] = req.Body
		}
		if err := relayClient.Send(c.Request.Context(), req.To, "pulse_test", data); err != nil {
			slog.Error("failed to send test email", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to send email"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"message": "email sent"})
	}
}
