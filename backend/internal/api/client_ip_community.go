package api

import "github.com/gin-gonic/gin"

// storeClientIPCommunity is StoreClientIPMiddleware in the Community Edition (Community Edition plan, Phase 1).
//
// 🔴 CLOUD'S HEADER TRUST DOES NOT CARRY OVER. Cloud prefers X-Bunny-Client-IP and the first X-Forwarded-For entry
// because only Bunny's edge can reach its origin (origin lockdown, Traefik's forwardedHeaders): a caller cannot forge
// either. A self-hosted install has no such guarantee. Anybody can send those headers straight to it, and a forged
// address would mint new visitors (the daily identity hashes it), dodge the rate limits and move the visit's country.
//
// So the Community Edition reads only gin's c.ClientIP(): the peer's own address, unless the peer is one of the
// trusted proxies the server set (config TRUSTED_PROXIES), in which case the X-Forwarded-For chain is walked from the
// right and the first address that is not a trusted proxy is the visitor. X-Bunny-Client-IP is never read.
func storeClientIPCommunity(c *gin.Context) {
	c.Set("clientIP", c.ClientIP())
	c.Next()
}
