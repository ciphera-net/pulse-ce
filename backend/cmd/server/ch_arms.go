package main

import (
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
)

// dashboardCHConfig is the dashboard user's ClickHouse client configuration with a pool of open and idle
// connections: main opens the customer client and the jobs client (PUL-96) from it, so the two can differ
// in nothing but their pools. Every wait (and every per-day state verdict) reads the ingest writer's
// watermark (pulse.ingest_state, target events): chdash's only production freshness signal.
func dashboardCHConfig(cfg *config.Config, open, idle int) chdash.Config {
	return chdash.Config{
		Addr:                strings.Split(cfg.ClickHouseAddr, ","),
		Database:            cfg.ClickHouseDatabase,
		Username:            cfg.ClickHouseUsername,
		Password:            cfg.ClickHousePassword,
		MaxOpenConns:        open,
		MaxIdleConns:        idle,
		ConnMaxLifetime:     cfg.ClickHouseConnMaxLifetime,
		DialTimeout:         cfg.ClickHouseDialTimeout,
		MaxQueryThreads:     cfg.ClickHouseMaxQueryThreads,
		MaxQueryMemoryBytes: int64(cfg.ClickHouseMaxQueryMemoryBytes),
		MaxRows:             cfg.DashboardCHMaxRows,
		WatermarkTolerance:  cfg.DashboardCHWatermarkTolerance,
	}
}

// installClickHouseArms installs every ClickHouse arm internal/database's routed reads take (PUL-96): on
// the dashboard client c the arms a customer request reaches, on jobs the arms only in-process jobs reach
// (the page_daily, funnel_daily and Journeys writers, site discovery, the path census, the decay
// watcher). An arm a customer request and a job share (funnels, page trends, the data window) stays on c.
// main passes its clients; a test may pass one for both. A function rather than main's inline block so a
// test installs exactly what main installs (TestCutTouchesNoPostgresEvents).
func installClickHouseArms(c, jobs *chdash.Client, cfg *config.Config) {
	// * The funnel reads route at any range (chFunnelsEligible, 16-11-2026); a scan of a window longer than
	// * DASHBOARD_CH_MAX_RANGE runs within the dashboard's own scan budget for such a range, else 422.
	database.SetFunnelCHArms(c.FunnelCHArmsWithScanGuard(cfg.DashboardCHTimeout, cfg.DashboardCHWatermarkBudget,
		cfg.DashboardCHMaxRange, int64(cfg.DashboardCHFilteredMaxScanRows)))
	// * PUL-17: the first counted pageview (the data window's floor and the native-history
	// * boundary of imports), read inside internal/database (data_window.go).
	database.SetFirstPageviewCHArm(c.FirstPageviewCHArm(cfg.DashboardCHTimeout, cfg.DashboardCHWatermarkBudget))
	// * Phase 4 step 5: the identity anchor's ClickHouse arm, on the ingest request path, with the
	// * Postgres lookup's own budget (database.FastQueryTimeout) and no watermark wait — a row
	// * pulse-cdc has not applied yet is a miss, counted (chdash.IdentityAnchorCH).
	database.SetIdentityAnchorCHArm(c.IdentityAnchorCHArm(database.FastQueryTimeout))
	// * PULSE-306: the visit trail and the live dots (visitors_ch_seam.go), with the dashboard
	// * engine's own per-attempt budgets.
	database.SetVisitorCHArms(c.VisitorCHArms(cfg.DashboardCHTimeout, cfg.DashboardCHWatermarkBudget))
	// * PUL-17: every other Visitors read — the roster in every sort, its exact pager total, the
	// * profile, the visit list and the attributes — from per-day state (ds_visit /
	// * ds_visitor_set, the rest raw), routed under CH_READ_VISITORS like the two above; same
	// * budgets (internal/database/visitors_state.go).
	database.SetVisitorStateArms(c.VisitorStateArms(cfg.DashboardCHTimeout, cfg.DashboardCHWatermarkBudget))
	// * The Visitors page in beta (PUL-85, 20-11-2026): the scoped list (the dashboard's filter, a quick
	// * tab, a sort by the site's own events), each row's day for the marks, the strip and a visit's
	// * campaign (internal/database/visitors_scoped.go). Raw reads over the range under the dashboard's
	// * scan budget for a filtered long range (DASHBOARD_CH_FILTERED_MAX_SCAN_ROWS); same budgets.
	database.SetVisitorScopedArms(c.VisitorScopedArms(cfg.DashboardCHTimeout, cfg.DashboardCHWatermarkBudget, int64(cfg.DashboardCHFilteredMaxScanRows)))
	// * PULSE-305: the Journeys producer's day read (database.ComputeJourneyDay). A background
	// * job reading a whole site-day, not an interactive card, so it gets 30 s rather than the
	// * dashboard's per-attempt budget — inside the pulse_dashboard profile's 60 s ceiling, and far
	// * inside the producer's own 5-minute per-site budget. On timeout the day reads Postgres.
	database.SetJourneyCHArm(jobs.JourneyCHArm(30*time.Second, cfg.DashboardCHWatermarkBudget))
	// * PUL-17: the data window's Journeys floor (one point read over journey_days), with the
	// * dashboard engine's own per-attempt budget.
	database.SetJourneyFirstDayCHArm(c.JourneyFirstDayCHArm(cfg.DashboardCHTimeout))
	// * Cut gate 9b: the producer's site discovery (every site with a stored event), an hourly
	// * background read of two narrow columns; the producer's own 30 s budget.
	database.SetEventSitesCHArm(jobs.EventSitesCHArm(30 * time.Second))
	// * The path-cardinality census (PULSE-236 D4): an hourly background pass, so a generous
	// * watermark budget — a transient CDC lag must not send its million-row read to the primary.
	database.SetPathCensusCHArm(jobs.PathCensusCHArm(2*time.Minute, 30*time.Second))
	// * PULSE-333: the page_daily writer's day read (database.ComputePageDailyDay), a background
	// * whole-day read like the census: a generous watermark budget so a transient CDC lag does
	// * not send the largest sites' 18-second Postgres aggregate back to the primary. The wait is
	// * EXACT (no tolerance): the writer's conviction self-heal depends on it.
	database.SetPageDailyCHArm(jobs.PageDailyCHArm(chdash.PageDailyDayTimeout, chdash.PageDailyDayWatermarkBudget))
	// * PULSE-333 phase 2: the funnels rollup writer's day read (database.QueryFunnelDayStatsTx) —
	// * a background whole-day read, same generous budget and EXACT wait as page_daily above,
	// * for the same conviction-self-heal reason.
	database.SetFunnelDailyCHArm(jobs.FunnelDailyCHArm(2*time.Minute, 30*time.Second))
	// * PUL-17 Phase 2: page_daily's readers. The trend is on a request path (the dashboard
	// * engine's per-attempt budget); the decay window is an hourly background read of one site
	// * (60 s, the pulse_dashboard profile's max_execution_time ceiling). Neither waits for the
	// * CDC watermark: pulse.page_daily is written by the aggregator, not the CDC stream.
	database.SetPageTrendsCHArm(c.PageTrendsCHArm(cfg.DashboardCHTimeout))
	database.SetPageDecayCHArm(jobs.PageDecayCHArm(60 * time.Second))
	// * The Search page's daily index check (migration 295): the site's most viewed pages to ask Google about, a
	// * background read of one site (60 s, as the decay window above).
	database.SetTopPathsCHArm(jobs.TopPathsCHArm(60 * time.Second))
	// * PUL-17 Phase 2: the saved-funnel readers' stored days (a request path: the dashboard
	// * engine's per-attempt budget). No watermark wait: pulse.funnel_daily is written by the
	// * funnels rollup writer, not the CDC stream.
	database.SetFunnelRollupCHArm(c.FunnelRollupCHArm(cfg.DashboardCHTimeout))
}
