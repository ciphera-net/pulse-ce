package api

import (
	"context"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── PULSE-236 B5 — the site list's daily visitors on the ClickHouse read router ────────────────
//
// Plan: an internal note §9.2. GET /sites/overview
// (GetSitesOverviewHandler) reads fourteen site-local days of visitors per site (seven before 24-11-2026) from the Postgres
// raw events (database.GetDailyVisitorsBatch; the `dashboard_daily` rollup until PUL-17 Phase 2,
// the legacy `daily_stats` table until D2). Under CH_READ_SITE_LIST each day is the dashboard's own
// exact single-day count instead (chdash.SiteListVisitors: per-day state where the day is built, a
// raw count otherwise), in the site's CURRENT timezone. A ClickHouse error is the read's error, never
// a Postgres answer (routeRead); the Postgres leaf serves the flag off and an ineligible request.
// The response shape does not change.
//

// CHSiteListSurface is the CH_READ_<SURFACE> name this route registers — CH_READ_SITE_LIST.
const CHSiteListSurface = "site_list"

// chSiteListEligible: the engine configured and reachable, and every listed site allowed on it.
// No import rule: the Postgres leaf reads native events only, never imported history, so the two
// arms answer the same question with or without an import.
func chSiteListEligible(cfg DashboardEngineConfig, sites []*database.Site) bool {
	if cfg.Mode == "" || cfg.Mode == "postgres" || cfg.Client == nil {
		return false
	}
	// * PUL-16: ClickHouse being unavailable does NOT make a request ineligible (that silently
	// * served Postgres). An eligible request is routed to ClickHouse and, if it is down, fails
	// * with database.ErrClickHouseUnavailable (routeRead) — no Postgres fallback.
	for _, s := range sites {
		if !siteEngineEligible(cfg, s.ID) {
			return false
		}
	}
	return true
}

// chSiteListSurfaceCtx tags ctx with CHSiteListSurface when the request is eligible, or returns it
// unchanged (the handler then reads the Postgres leaf exactly as before).
func chSiteListSurfaceCtx(ctx context.Context, sites []*database.Site) context.Context {
	if chSiteListEligible(dashboardEngineConfig(), sites) {
		return analytics.WithSurface(ctx, CHSiteListSurface)
	}
	return analytics.WithIneligible(ctx, CHSiteListSurface)
}

// chSiteListArm builds the route's ClickHouse arm: for every site, the overviewFetchDays site-local days
// ending on the site's own today (the days buildSiteOverview renders, and the 7 before them for the
// change), keyed like the Postgres leaf (site id → YYYY-MM-DD → visitors). One live-concurrency slot
// for the whole request.
func chSiteListArm(router *chread.Client, sites []*database.Site, now time.Time) func(context.Context) (map[string]map[string]int, error) {
	return func(ctx context.Context) (map[string]map[string]int, error) {
		cc := router.CHClient()
		if cc == nil {
			return nil, errCHReadRouterUnavailable
		}
		timeout, watermarkBudget := chListArmTimeout()
		chCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()

		release, err := acquireDashboardCHLiveSlot(chCtx)
		if err != nil {
			return nil, err
		}
		defer release()

		req := make([]chdash.SiteListSite, 0, len(sites))
		for _, s := range sites {
			loc := siteLocation(s.Timezone)
			local := now.In(loc)
			today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
			req = append(req, chdash.SiteListSite{
				SiteID: s.ID, Timezone: loc.String(), Loc: loc,
				Start: today.AddDate(0, 0, -(overviewFetchDays - 1)),
				End:   today.AddDate(0, 0, 1).Add(-time.Microsecond),
			})
		}
		// Per-day state only while the day-state engine is on (DASHBOARD_CH_DAYSTATE, the same kill
		// switch the dashboard and the Pages table obey); off, every day is counted raw.
		dsCfg := daystateEngineConfig()
		useState := daystateMode(dsCfg) != "off" && dsCfg.Client != nil
		return cc.SiteListVisitors(chCtx, req, useState, daystateOpenDayMode(dsCfg), watermarkBudget)
	}
}
