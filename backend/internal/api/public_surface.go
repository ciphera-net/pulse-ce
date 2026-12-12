package api

import (
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database"
)

// The anonymous share surface, and why it needs to be a thing the code can name.
//
// ═══ THE DEFECT ═══
//
// verifySiteAccess answers ONE question — may this request see this site — and
// returns a *database.Site. It cannot say HOW access was granted, so "a member of
// the owning organization" and "anybody on the internet, because is_public is true"
// arrive at every downstream handler indistinguishable from one another.
//
// RegisterDualRoutes then registered all 34 dashboard handlers on both the
// JWT-authenticated /api/v1 group and the anonymous /api/v1/public group, with the
// same handler function and no caller distinction anywhere below it. Every one of
// them called ParseFilters. Measured anonymously against production, 16-08-2026, no
// credential of any kind:
//
//	GET /api/v1/public/sites/<id>/stats?filters=v2:city|is|Ravensburg
//	  → {"pageviews":3,"visitors":1,...}
//
// and pivoting that one filter across the other dimensions returned one person's
// session: the pages they read, Edge on desktop, referrer ciphera.net, screen
// 2445x1389, entry /, exit /share/:id. A filter naming a country with no traffic
// returned a distinguishable TRUE ZERO — an existence oracle, which the public-API
// threat model then treated as a published contract violation and which the keyed
// /api/public/v1 surface, one file away, explicitly withheld (publicv1.go,
// MapPublicStats) until D8 removed that floor on 21-10-2026.
//
// Six independent area audits reached this surface without being pointed at it.
//
// ═══ THE FIX, AND WHY IT IS A GROUP AND NOT A CHECK ═══
//
// The obvious repair — strip `filters` where the public group is registered — fixes
// today's routes and nothing else: the next handler added to that group inherits the
// full-fidelity behaviour again, silently, and the audit that catches it is a year
// away. So the caller class becomes a property of the GROUP, set once by middleware
// at the point the group is constructed. A route cannot be added to the anonymous
// group without inheriting it, because there is nowhere else to add it.
//
// That is the difference between a bug that was fixed and a bug that has been made
// unrepresentable, which is the standard this codebase has already paid to learn.
const publicSurfaceKey = "pulse.public_surface"

// PublicSurfaceMiddleware marks every request on the group it is installed on as
// coming from the anonymous share surface.
//
// Install it on the GROUP (public.Use(...)), never per-route. Per-route is how the
// next handler gets added without it.
func PublicSurfaceMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Set(publicSurfaceKey, true)
		c.Next()
	}
}

// IsPublicSurface reports whether this request arrived on the anonymous share
// surface rather than the authenticated dashboard API.
//
// It reads the group marker rather than inspecting the request path, because a path
// check is a second source of truth about routing that drifts the moment a group is
// renamed or mounted somewhere else.
func IsPublicSurface(c *gin.Context) bool {
	v, ok := c.Get(publicSurfaceKey)
	if !ok {
		return false
	}
	b, _ := v.(bool)
	return b
}

// rejectFilterOnPublicSurface writes the 400 for a `filters=` parameter that arrived
// on the anonymous share surface, and reports that it did so.
//
// 🔴 It REFUSES rather than ignoring, and the difference matters. Silently dropping
// the parameter would return an unfiltered body to a caller who asked for a filtered
// one — a wrong answer presented as a right one, which is worse than an error and is
// the exact failure shape ("no silent failures") this codebase keeps paying for. A
// 400 says what happened.
//
// Nothing legitimate breaks. The share page (app/share/[id]) calls exactly four
// endpoints — dashboard, stats, daily, realtime — and pulse-frontend's buildQuery
// never appends `filters` to any public request. Filtering remains available on the
// authenticated dashboard, where the caller is a member of the owning organization,
// and on the API-key surface.
func rejectFilterOnPublicSurface(c *gin.Context) {
	c.JSON(http.StatusBadRequest, gin.H{
		"error": "filters are not available on a shared dashboard",
		"detail": "A shared dashboard serves whole-site aggregates only. Filtering an " +
			"anonymous surface can narrow a result set to a single visitor, so the " +
			"parameter is refused rather than ignored. Use the authenticated dashboard, " +
			"or the API-key read API at /api/public/v1.",
	})
}

// ─── Member vs public-scoped reads ───────────────────────────────────────────
//
// IsPublicSurface answers "did this arrive on the anonymous /api/v1/public group".
// That is necessary but not sufficient, because verifySiteAccess grants a PUBLIC site
// to ANY authenticated caller through its is_public fall-through — including a caller
// from a DIFFERENT organisation, on the authenticated /api/v1 group where
// IsPublicSurface is false. Before this, such a caller reached the dimension queries
// with filters honoured and no floor, and could pivot another tenant's public site
// down to a single visitor. That is the same disclosure class the funnels D2 fix
// closed for five funnel handlers and nobody else.
//
// The filter refusal (and, until D8 removed it on 21-10-2026, the floor) must therefore key off AUTHORISATION — was the
// caller a member of the site's organisation — not off the route group alone.
// verifySiteAccess and verifySiteOwnership record membership here; the read gates ask
// isPublicScopedRead. The default when the key is UNSET is the secure one (treated as
// public-scoped), so a read handler that reached a gate without recording membership
// serves share content rather than leaking a member read.
const siteMemberKey = "pulse.site_member"

// markSiteMember records whether access to the site was granted by organisation
// membership (true) or by the public / share-password fall-through (false).
func markSiteMember(c *gin.Context, isMember bool) { c.Set(siteMemberKey, isMember) }

// callerIsSiteMember reports whether the caller was authorised as a member of the
// site's organisation (owner or org member).
func callerIsSiteMember(c *gin.Context) bool {
	v, ok := c.Get(siteMemberKey)
	if !ok {
		return false
	}
	b, _ := v.(bool)
	return b
}

// isPublicScopedRead reports whether this read must be served as anonymous share
// content: whole-site aggregates only, unfiltered, fixed day-granular
// windows. True on the anonymous share group, and true for any authenticated caller
// granted access by the is_public fall-through rather than by membership.
//
// The one exception is the demo site on the public surface (PUL-34, D9): the public share gate marks its
// reads full-fidelity, because its data is synthetic (D6), so the demo behaves exactly like the product.
func isPublicScopedRead(c *gin.Context) bool {
	if isPublicFullFidelity(c) {
		return false
	}
	return IsPublicSurface(c) || !callerIsSiteMember(c)
}

// ─── Fixed windows for public-scoped reads (F1: range-differencing) ──────────
//
// publicSharePeriods is the closed set of windows a public-scoped read may request.
// Arbitrary start_date/end_date is refused there: the caller choosing both endpoints
// is exactly what lets two independently-floored responses be subtracted to a single
// day's per-dimension cells — a deanonymisation the n>=5 floor could not prevent because
// it floored each response in isolation. 🔁 D8 (21-10-2026) removed that floor from every
// surface, so these windows no longer protect one; they stay as the share page's fixed set
// until the Sharing round (PUL-34 Phase 5) rules on what a customer's link may ask for.
//
// The set is deliberately FOUR windows, chosen so that NO TWO differ by exactly one
// day — until D8 (21-10-2026) the pair could otherwise be subtracted to isolate that one
// day's below-floor cells, the same primitive under a different door. `today` and
// `yesterday` are disjoint single days; 7d and 30d each differ from
// those and from each other by more than a day (7d−today = 6d, 30d−7d = 23d). Note
// week/month/year are intentionally EXCLUDED: until D8 `week − today` on a Tuesday isolated
// Monday and `30d − week` a span, a real differencing lattice. 1h/24h are
// excluded too: the public surface is day-granular (see clampPublicScopedInterval).
// The frontend share page only ever sends these four, so nothing legitimate is lost.
var publicSharePeriods = []string{"today", "yesterday", "7d", "30d"}

func isPublicSharePeriod(p string) bool {
	for _, a := range publicSharePeriods {
		if p == a {
			return true
		}
	}
	return false
}

// publicShareRowLimit is the FIXED dimension-row limit for public-scoped reads. It is
// forced, not capped: the share page renders ten rows, and a public read gets those ten
// whatever `limit` asks for. (Until D8, 21-10-2026, a varying `limit` was also a
// cardinality oracle against rows_withheld: the measured probe walked limit 10→100→500→1000
// to count a site's floored rows without seeing one.)
const publicShareRowLimit = 10

// publicShareDefaultPeriod is the single source of the default window for a
// public-scoped read — used both to resolve the range and to key the cache, so the two
// cannot drift.
const publicShareDefaultPeriod = "30d"

// resolvePublicScopedRange resolves the query window for a read, refusing an arbitrary
// date range on a public-scoped read (F1) and accepting only an allowlisted period=.
// Member reads delegate to memberRange (the dashboard's surface), where arbitrary ranges
// and period=all are allowed — and ONLY member reads: `all` is not in publicSharePeriods,
// so a public-scoped read asking for it is refused below like any other unlisted window.
// Returns the resolved period (empty for a member custom range) so the caller keys its
// cache on the same value the range came from. Returns ok=false after writing the error.
func resolvePublicScopedRange(c *gin.Context, db DataWindowReader, site *database.Site) (start, end time.Time, resolvedPeriod string, ok bool) {
	timezone := site.Timezone
	startStr := c.DefaultQuery("start_date", "")
	endStr := c.DefaultQuery("end_date", "")
	period := c.DefaultQuery("period", "")

	if isPublicScopedRead(c) {
		if startStr != "" || endStr != "" {
			BadRequest(c, "a shared dashboard serves fixed periods only; pass period= (e.g. 7d, 30d), not start_date/end_date")
			return time.Time{}, time.Time{}, "", false
		}
		if period == "" {
			period = publicShareDefaultPeriod
		}
		if !isPublicSharePeriod(period) {
			BadRequest(c, "period must be one of: "+strings.Join(publicSharePeriods, ", "))
			return time.Time{}, time.Time{}, "", false
		}
		s, e, err := ResolvePeriod(period, timezone)
		if err != nil {
			BadRequest(c, err.Error())
			return time.Time{}, time.Time{}, "", false
		}
		return s, e, period, true
	}

	s, e, ok := memberRange(c, db, site, database.SurfaceDashboard, startStr, endStr, period)
	if !ok {
		return time.Time{}, time.Time{}, "", false
	}
	return s, e, period, true
}

// clampPublicScopedInterval forces the day interval on a public-scoped read (F2). The
// standalone /daily and the dashboard time series otherwise accept interval=minute
// (7-day cap) and interval=hour (366-day cap); on a low-traffic public site a
// minute or hour bucket reading one visitor is that person's arrival time to the
// minute, carrying their duration and scroll — a timeline no row floor ever touched
// (and there is none since D8, 21-10-2026). Member reads keep the interval they asked for.
func clampPublicScopedInterval(c *gin.Context, interval string) string {
	if isPublicScopedRead(c) {
		return "day"
	}
	return interval
}
