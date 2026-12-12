//go:build community

package main

import (
	"net"
	"net/http"

	"github.com/ciphera/pulse-backend/internal/api"
	"github.com/gin-gonic/gin"
)

// metricsGuard answers /metrics only to a caller on loopback or a private network (review F8,
// an internal note). With the front door on, /metrics never reaches the
// router from outside: the front door forwards it to the dashboard, which answers 404. With
// DASHBOARD_INTERNAL_URL=off the router is the whole server, and without this anyone could read the per-route counts
// and latencies. A scraper on the same host or Docker network reads it as before; everyone else gets the 404 an
// unmounted route gives.
func (*cloudServices) metricsGuard() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !privateCaller(api.ClientIP(c)) {
			c.AbortWithStatus(http.StatusNotFound)
			return
		}
		c.Next()
	}
}

// privateCaller: a loopback or private (RFC 1918, fc00::/7) address. Anything else, an empty or unreadable one
// included, is not.
func privateCaller(addr string) bool {
	ip := net.ParseIP(addr)
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate())
}
