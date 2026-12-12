package api

import (
	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/cache"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
)

// PublicShareRouteList is the public share surface the API serves (cmd/server/main.go registers it). It lives
// here, not inline in main.go, so public_share_routes_test.go can replay the real list: route by route, which
// page it serves and whether a customer's share link may be served it at all (routes.go explains the rules).
//
// The ShareRoutes are the five endpoints a customer's link has always been served, plus the dashboard's layout (PUL-88). Every other route is a
// DemoRoute: the demo site (synthetic data, D6) is served the real product's whole read surface, page by page
// (D9); a customer's link is not, until the Sharing options round (D10) decides each page.
func PublicShareRouteList(db *database.Client, cfg *config.Config, presence RealtimeReader, dashboardCache *cache.DashboardCache, stats []StatsRouteEntry, botFilterRange gin.HandlerFunc) []PublicShareRoute {
	routes := []PublicShareRoute{
		ShareRoute("/sites/:id/stats", SharePageDashboard, GetStatsHandler(db)),
		ShareRoute("/sites/:id/daily", SharePageDashboard, GetDailyStatsHandler(db)),
		ShareRoute("/sites/:id/realtime", SharePageDashboard, GetRealtimeHandler(db, presence)),
		ShareRoute("/sites/:id/dashboard", SharePageDashboard, GetDashboardHandler(db, dashboardCache)),
		ShareRoute("/sites/:id/page-preview", SharePageDashboard, PublicPagePreviewHandler(db)),
		// The team's layout of the dashboard, or null for the standard one.
		ShareRoute("/sites/:id/dashboard-layout", SharePageDashboard, PublicDashboardLayoutHandler(db)),
		// The Bots widget's read (Cerberus v2 ask 15): counts only, and only while the site's team has the beta.
		ShareRoute("/sites/:id/bot-filter/range", SharePageDashboard, botFilterRange),

		DemoRoute("/sites/:id", SharePageAny, PublicSiteHandler()),
		DemoRoute("/sites/:id/data-window", SharePageAny, GetSiteDataWindowHandler(db)),
		DemoRoute("/sites/:id/goals", SharePageDashboard, ListGoalsHandler(db)),

		DemoRoute("/sites/:id/funnels", SharePageFunnels, ListFunnelsHandler(db)),
		DemoRoute("/sites/:id/funnels/:funnelID", SharePageFunnels, GetFunnelHandler(db)),
	}
	// * The paid editions' pages (uptime, the CDN, page speed: Community Edition plan, D12; Search Console and Bing since
	// * the pre-launch batch of 10-12-2026) come from paidShareRoutes, which the free Community Edition does not have
	// * (public_share_routes_paid.go).
	routes = append(routes, paidShareRoutes(db, cfg)...)
	return append(routes, DemoStatsRoutes(stats)...)
}
