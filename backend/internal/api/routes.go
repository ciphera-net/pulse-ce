package api

import (
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
)

// * StatsRouteEntry describes one stats/dashboard endpoint on the authenticated
// * dashboard API. Every one answers `private, no-cache` (CacheControlMiddleware): since 10-12-2026 no route
// * carries a browser cache window of its own.
type StatsRouteEntry struct {
	Path    string
	Handler gin.HandlerFunc
}

// * StatsRoute is a convenience constructor for StatsRouteEntry.
func StatsRoute(path string, handler gin.HandlerFunc) StatsRouteEntry {
	return StatsRouteEntry{Path: path, Handler: handler}
}

// * BuildStatsRoutes collects variadic StatsRouteEntry values into a slice.
func BuildStatsRoutes(routes ...StatsRouteEntry) []StatsRouteEntry {
	return routes
}

// RegisterStatsRoutes registers the dashboard endpoints on the AUTHENTICATED group.
//
// ⚠️ It used to be RegisterDualRoutes, and registered every entry on the anonymous
// /api/v1/public group as well — same handler, same parser, no caller distinction.
// That is how ~34 dashboard endpoints, including journeys, funnels, goal properties,
// cities and screen resolutions, became readable by anybody with a share link, and
// filterable down to a single visitor. The reproduction is in public_surface.go.
//
// There is no "dual" any more, deliberately. The two surfaces are two lists with two
// registration functions, so widening the anonymous one is an edit somebody makes on
// purpose in a file that explains what it costs — rather than a side effect of adding
// a row to a table whose other column happened to be public.
func RegisterStatsRoutes(protected *gin.RouterGroup, rdb *redis.Client, cfg *config.Config, db *database.Client, routes []StatsRouteEntry) {
	for _, r := range routes {
		protected.GET(r.Path, TieredRateLimitMiddleware(rdb, cfg, "expensive"),
			CacheControlMiddleware(), ReadReplicaMiddleware(db), DaystateViewMiddleware(db), r.Handler)
	}
}

// The public share surface: what a share link and the public demo may read.
//
// Until 20-10-2026 this was a CLOSED list of five endpoints behind one struct, and its header read
// "ADDING TO THIS LIST IS A PRIVACY DECISION, not a routing one". That decision has now been made, on purpose
// (PUL-34; rulings D5, D9, D10 in an internal note §2):
// every aggregate page of the dashboard may be shared, and the demo serves them all. What keeps it a
// decision rather than a side effect:
//
//   - every route DECLARES its page (PublicShareRoute.Page) and whether a customer's link may be served it
//     at all (DemoOnly); the PublicShareGate in front of it serves it only to the demo site (synthetic
//     data, D6) or, for a non-DemoOnly route, to a site whose owner shares that page (sites.share_pages;
//     every existing link: the dashboard only, migration 245). In Phase 1 a customer's link is served
//     exactly the five endpoints it always was;
//   - the list below never names Visitors (one row per person) or any settings, team, billing, import,
//     export, report or write route, and public_share_routes_test.go asserts that against the routes gin
//     actually registers;
//   - non-demo public reads stay public-scoped (public_surface.go: no filters, fixed windows, day
//     interval), whatever page they are on. There is no floor on any surface since D8 (21-10-2026).
//
// Before adding a route: what does its thinnest row describe? On a customer's link it is served
// public-scoped; on the demo it is served exactly as a member sees it, which is safe only on synthetic data.

// NewPublicShareGroup constructs the anonymous share group WITH its marker already
// installed, and is the only supported way to make one.
//
// The marker cannot be left off, because there is no step at which a caller could
// leave it off: it is not "install this middleware, then register your routes", it
// is "here is a group that is already marked". A constructor that cannot produce an
// unmarked group is a stronger guarantee than a comment asking the next person to
// remember, and this codebase has a documented history of the comment version
// failing — the whole reason this file changed is that `RegisterDualRoutes` looked
// like a routing convenience and was actually a privacy decision.
//
// PATH: mounting the group somewhere other than /api/v1/public is fine. Nothing
// downstream inspects the path; IsPublicSurface reads the marker, deliberately, so
// that renaming or re-mounting the group cannot silently un-mark it.
func NewPublicShareGroup(router *gin.Engine, rdb *redis.Client, cfg *config.Config, path string) *gin.RouterGroup {
	g := router.Group(path)
	g.Use(PublicSurfaceMiddleware())
	g.Use(RateLimitMiddleware(rdb, cfg, "general"))
	// * Every answer of the group is `private, no-cache`, as the member routes' are (CacheControlMiddleware).
	g.Use(CacheControlMiddleware())
	return g
}

// RegisterPublicShareRoutes installs the public share surface on a group built by NewPublicShareGroup: each
// route GET only, behind the PublicShareGate for its page, then the stats chain the member routes carry.
//
// 🔴 Carries ReadReplicaMiddleware too (PULSE-196 follow-on): an anonymous shared dashboard is the same
// GET/read-only shape as the authenticated stats routes, and with no caller to rate-limit by account, a
// popular share link (and the demo on the marketing home page) is exactly the read load the primary must not
// carry. With no replica configured or an unhealthy one, nothing changes.
func RegisterPublicShareRoutes(public *gin.RouterGroup, rdb *redis.Client, cfg *config.Config, db *database.Client, routes []PublicShareRoute) {
	registerPublicShareRoutes(public, rdb, cfg, db, db, routes)
}

// registerPublicShareRoutes is RegisterPublicShareRoutes with the gate's site store separate, so a test can
// admit a site without a database. ReadReplicaMiddleware runs BEFORE the gate: the gate's site read is the
// route's first query and must get the replica and its relaxed deadline like every query after it.
func registerPublicShareRoutes(public *gin.RouterGroup, rdb *redis.Client, cfg *config.Config, db *database.Client, sites SiteAccessStore, routes []PublicShareRoute) {
	expensive := func() gin.HandlerFunc { return TieredRateLimitMiddleware(rdb, cfg, "expensive") }
	// PUL-97: one per-pod cache for the demo site's answers, last before the handler (demo_response_cache.go). It
	// caches only what the gate marks as the demo site; a customer's share link passes through it untouched.
	demo := newDemoResponseCache(demoResponseCacheTTL, demoResponseCacheMaxBytes, demoResponseCacheMaxEntry)
	for _, r := range routes {
		// * The group's CacheControlMiddleware (NewPublicShareGroup) sets every route's Cache-Control.
		chain := []gin.HandlerFunc{expensive(), ReadReplicaMiddleware(db), PublicShareGate(sites, r.Page, r.DemoOnly)}
		chain = append(chain, DaystateViewMiddleware(db), demo.Middleware(), r.Handler)
		public.GET(r.Path, chain...)
	}
}

// * ReadReplicaMiddleware marks the request's context so its plain reads may be served by
// * postgres-main's hot standby (PULSE-196, internal/database/replica.go). Only the dashboard's
// * stats routes (authenticated and the anonymous share surface) carry it: they are GET,
// * read-only, and the load the primary must not carry. Writes made under the mark still go to
// * the primary, and with no replica configured or a replica that failed its last health check,
// * nothing changes.
// *
// * While the replica is healthy (re-checked by every query as it takes its deadline, PULSE-196
// * follow-on), queries get a relaxed per-query deadline of replicaRelaxedDeadline: the replica's own
// * max_standby_streaming_delay is 30s, so a query may legitimately need longer than the
// * request path's ordinary 8-12s budget to finish rather than be cancelled by our own timeout
// * before Postgres would ever cancel it for replay conflict. Any query issued while the replica is
// * unhealthy (from the start, or because it failed mid-request) keeps today's limits: it lands on
// * the primary, which must not be given a longer leash.
// *
// * db may be nil (tests that exercise routing without a database), in which case this behaves
// * exactly as before: the context is marked for replica eligibility but never relaxed.
func ReadReplicaMiddleware(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx := database.WithReadReplica(c.Request.Context())
		if db != nil {
			// * Re-checked per query (WithRelaxedDeadlineWhile): a query that falls back to the
			// * primary because the replica turned unhealthy mid-request keeps today's limits.
			ctx = database.WithRelaxedDeadlineWhile(ctx, replicaRelaxedDeadline, db.ReplicaHealthy)
		}
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}

// * replicaRelaxedDeadline is the per-query floor ReadReplicaMiddleware applies while the
// * replica is healthy. Kept under the replica's max_standby_streaming_delay
// * (30s) so a relaxed query is cancelled by our own deadline before Postgres would cancel it
// * for replay conflict, never after.
const replicaRelaxedDeadline = 20 * time.Second

// ShareRoutesCustomerEndpoints names the paths a customer's share link is served: the five it always was, since
// 24-11-2026 the site's dashboard layout (PUL-88), which names widgets and their sizes and carries no visitor data, and
// since 01-12-2026 the Bots widget's read (the ruling that day: the widget shows wherever it is placed, share
// links and the demo included), which answers counts only and only while the site's team has the beta.
// DemoStatsRoutes skips them, because they are registered once, as ShareRoutes.
var ShareRoutesCustomerEndpoints = []string{
	"/sites/:id/stats",
	"/sites/:id/daily",
	"/sites/:id/realtime",
	"/sites/:id/dashboard",
	"/sites/:id/page-preview",
	"/sites/:id/dashboard-layout",
	"/sites/:id/bot-filter/range",
}

// DemoStatsRoutes turns the member stats routes into demo-only public routes, each with its page: journeys
// and funnels routes to their pages, the pages table and its scroll read to "pages", everything else to
// "dashboard". It never returns a Visitors route (one row per person) and skips the five customer endpoints.
func DemoStatsRoutes(stats []StatsRouteEntry) []PublicShareRoute {
	var out []PublicShareRoute
	for _, r := range stats {
		if strings.Contains(r.Path, "/visitors") || slices.Contains(ShareRoutesCustomerEndpoints, r.Path) {
			continue
		}
		page := SharePageDashboard
		switch {
		case strings.HasPrefix(r.Path, "/sites/:id/journeys"):
			page = SharePageJourneys
		case strings.HasPrefix(r.Path, "/sites/:id/funnels"):
			page = SharePageFunnels
		case r.Path == "/sites/:id/pages/table", r.Path == "/sites/:id/pages/scroll":
			page = SharePagePages
		}
		out = append(out, DemoRoute(r.Path, page, r.Handler))
	}
	return out
}
