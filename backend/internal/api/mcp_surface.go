package api

import (
	"log/slog"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/permissions"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// * MountMCPSurface mounts the WHOLE Pulse Analytics MCP surface — /mcp, the
// * discovery documents, /oauth/*, the consent API and Connected apps — behind
// * ONE gate: the mcp-disabled kill switch (threat model T24a). Engaged, every
// * one of those paths answers exactly what the router answers for a path that
// * does not exist, so the surface can be stopped at runtime without a rollout:
// * grants and tokens are kept, and nothing is exposed (registration, the CIMD
// * fetcher, the token endpoint) while it is off. It fails OPEN: until Unleash
// * has answered once the surface is served, so an Unleash that is down at boot
// * does not take MCP down with it.
// *
// * The gate is the first handler of a group and every route below is
// * registered through that group, so a route added to the surface is gated by
// * construction (TestMCPSurfaceIsOneFlag lists them all and fails on one it
// * does not know).
func MountMCPSurface(router *gin.Engine, cfg *config.Config, flags features.Flags, db *database.Client, rdb *redis.Client,
	resolver *permissions.Resolver, tools MCPDeps, cimd *CIMDFetcher) {
	surface := router.Group("", KillSwitchGate(flags, features.MCPDisabled, features.FailOpen))

	tools.Grants, tools.Perms, tools.BaseURL = db, resolver, cfg.MCPPublicBaseURL
	MountMCP(surface, tools)

	as := &MCPOAuth{DB: db, Redis: rdb, Perms: resolver, BaseURL: cfg.MCPPublicBaseURL,
		FrontendURL: cfg.FrontendURL, CIMD: cimd}
	MountMCPOAuth(surface, as)

	// * The consent page's backend and Settings → Connected apps: the session
	// * chain of the API-key routes, but BEARER ONLY (D-TM10).
	//
	// * PULSE-89 (§7 Phase 2, §12's 27-09-2026 build spec): ResolveTeam and
	// * RequireTeam are mounted PER ROUTE, only on the three routes that act on
	// * a team (approve, list and disconnect connected apps). Reading or
	// * denying a connect request must work for any signed-in person whatever
	// * the header says: ResolveTeam refuses a header naming a team the person
	// * has left, so at group level a stale header would have locked someone
	// * out of refusing a connection request, which needs no team at all.
	requirePerm := func(p permissions.Permission) gin.HandlerFunc { return RequirePermission(db, resolver, p) }
	// Ended sessions are refused here too (internal/sessionmark); nil without Redis.
	var marks redis.Cmdable
	if rdb != nil {
		marks = rdb
	}
	g := surface.Group("/api/v1")
	g.Use(AuthMiddleware(cfg, marks), RequireAuth(), RequireBearerSession(),
		CSRFMiddleware(), RateLimitMiddleware(rdb, cfg, "general"))
	g.GET("/connect/requests/:id", as.GetConnectRequest)
	g.POST("/connect/requests/:id/deny", RequireJSONContentType(), as.DenyConnectRequest)
	g.POST("/connect/requests/:id/approve", RequireJSONContentType(), ResolveTeam(db), RequireTeam(),
		requirePerm(permissions.IntegrationsManage), as.ApproveConnectRequest)
	g.GET("/connected-apps", ResolveTeam(db), RequireTeam(),
		requirePerm(permissions.IntegrationsManage), as.ListConnectedApps)
	g.DELETE("/connected-apps/:id", ResolveTeam(db), RequireTeam(),
		requirePerm(permissions.IntegrationsManage), as.DisconnectApp)

	slog.Info("mcp server mounted", "resource", MCPResourceURL(cfg.MCPPublicBaseURL),
		"issuer", cfg.MCPPublicBaseURL, "consent", cfg.FrontendURL+"/connect", "kill_switch", features.MCPDisabled)
}
