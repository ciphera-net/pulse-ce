//go:build community

package ceauth

import "github.com/gin-gonic/gin"

// clientAddress is the caller's address, for the per-address counters (sign-in failures, sign-ups, forgotten
// passwords, passkey sign-ins, re-authentication): the one api.StoreClientIPMiddleware saved under "clientIP" before
// api.IPWiperMiddleware wiped the request's.
//
// 🔴 Never c.ClientIP() here. The router runs the wiper before every handler (cmd/server/main.go), which sets
// RemoteAddr to 0.0.0.0:0 and deletes the forwarding headers, so c.ClientIP() answers 0.0.0.0 for every caller.
// Until 08-12-2026 these counters read it, and each per-address limit was one bucket for the whole internet: 50 failed
// sign-ins from anyone locked everyone out for 15 minutes (review F5, an internal note
// review.md). The fallback is for a handler mounted without the two middlewares, as internal/api's getClientIP does.
func clientAddress(c *gin.Context) string {
	if v, ok := c.Get("clientIP"); ok {
		if s, ok := v.(string); ok && s != "" {
			return s
		}
	}
	return c.ClientIP()
}
