package api

import (
	"context"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── PULSE-306 — the visitor explorer on the ClickHouse read router ──────────────────────────────
//
// The roster's two whole-live-range raw statements (the total's distinct identities and the
// recency walk's live segment) route inside internal/database (database.CHVisitorsSurface,
// visitors_ch_seam.go). This file only TAGS the request's ctx when the engine can serve it; the
// routing, the ClickHouse arms and the per-call Postgres fallback live behind that seam. A live
// range is at most the open site-local day plus one floor-clamped partial day whatever range is
// requested, so there is no range rule; the visitor explorer reads no imported history.

func chVisitorsEligible(cfg DashboardEngineConfig, siteID string) bool {
	if cfg.Mode == "" || cfg.Mode == "postgres" || cfg.Client == nil {
		return false
	}
	// * PUL-16: ClickHouse being unavailable does NOT make a request ineligible (that silently
	// * served Postgres). An eligible request is routed to ClickHouse and, if it is down, fails
	// * with database.ErrClickHouseUnavailable (routeRead) — no Postgres fallback.
	return siteEngineEligible(cfg, siteID)
}

// chVisitorsSurfaceCtx tags ctx with the visitors surface when eligible, or returns it unchanged
// (every visitor read then runs exactly as before, on Postgres).
func chVisitorsSurfaceCtx(ctx context.Context, siteID string) context.Context {
	if chVisitorsEligible(dashboardEngineConfig(), siteID) {
		return analytics.WithSurface(ctx, database.CHVisitorsSurface)
	}
	return analytics.WithIneligible(ctx, database.CHVisitorsSurface)
}
