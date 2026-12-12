package api

import (
	"context"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── PULSE-236 Track D — the funnel routes on the ClickHouse read router (plan §9.3) ────────────
//
// The funnel reads route their live scans inside internal/database (database.CHFunnelsSurface,
// funnels_ch_seam.go): the per-day primitive and the whole-range chained query. This file only
// TAGS a request's ctx when it is eligible; the routing, the ClickHouse arm and the per-call
// Postgres fallback all live behind that seam. Tagged: saved-funnel stats, the all-funnels list,
// trends, preview and breakdown (whose exit pages and breakdown statements have ClickHouse twins
// too). Still Postgres when tagged: GetFunnelTrends' own raw query for a filtered or sub-day range
// (its hourly/partial-day buckets do not decompose into the per-day primitive), which never
// consults the tag.

// chFunnelsEligible: the engine configured and reachable, and the site allowed on it. Funnels read no
// imported history, so there is no import rule.
//
// 🔁 No range rule since 16-11-2026. It refused every range over DASHBOARD_CH_MAX_RANGE (745 h in
// production), and since the ingest cut an ineligible funnel read has no Postgres to fall to, so the
// Funnels page and the dashboard's Funnels tab answered 422 for any range past a month, All time
// included. The rule judged the request's whole range, but an unfiltered, day-aligned read is many
// small reads: funnel_daily for confirmed days and one live scan per other day (readFunnelStatsMerged).
// The scans that do cover a whole range (a filtered or sub-day range's stats, exit pages, breakdown,
// trends) are bounded where they run: chdash's FunnelCHArmsWithScanGuard admits a window over
// DASHBOARD_CH_MAX_RANGE only within the scan budget, else chdash.ErrTooManyRows (422, a shorter range).
func chFunnelsEligible(cfg DashboardEngineConfig, siteID string, start, end time.Time) bool {
	if cfg.Mode == "" || cfg.Mode == "postgres" || cfg.Client == nil {
		return false
	}
	// * PUL-16: ClickHouse being unavailable does NOT make a request ineligible (that silently
	// * served Postgres). An eligible request is routed to ClickHouse and, if it is down, fails
	// * with database.ErrClickHouseUnavailable (routeRead) — no Postgres fallback.
	return siteEngineEligible(cfg, siteID)
}

// chFunnelsSurfaceCtx tags ctx with the funnels surface when eligible, or returns it unchanged
// (every funnel read then runs exactly as before, on Postgres).
func chFunnelsSurfaceCtx(ctx context.Context, siteID string, start, end time.Time) context.Context {
	if chFunnelsEligible(dashboardEngineConfig(), siteID, start, end) {
		return analytics.WithRangeEnd(analytics.WithSurface(ctx, database.CHFunnelsSurface), end)
	}
	return analytics.WithIneligible(ctx, database.CHFunnelsSurface)
}
