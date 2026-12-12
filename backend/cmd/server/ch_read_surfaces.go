package main

import (
	"github.com/ciphera/pulse-backend/internal/api"
	"github.com/ciphera/pulse-backend/internal/database"
)

// knownCHReadSurfaceList is every CH_READ_<SURFACE> the process resolves at boot (main, where the
// history of each entry is written), and so every surface the ingest cut requires on
// (ingestCutSurfacesNotOn) and refuses without the cut (clickHouseWithoutTheCutProblems). A function
// rather than main's literal so a test installs the router main installs (TestCutTouchesNoPostgresEvents).
func knownCHReadSurfaceList() []string {
	// * The edition's own surfaces come last (editionCHReadSurfaces: cloud.go, community.go).
	return append([]string{api.CHEventPropertiesSurface, api.CHListsSurface, api.CHSeriesSurface, api.CHStatsSurface, api.CHCampaignsSurface, api.CHGoalsSurface,
		api.CHPublicAPISurface, api.CHMCPSurface, api.CHExportSurface, api.CHReportsSurface, api.CHPagesTableSurface, api.CHSiteListSurface, database.CHFunnelsSurface, database.CHVisitorsSurface, database.CHJourneysSurface, database.CHPathCardinalitySurface, database.CHPageDailySurface,
		// * PULSE-333 phase 2: the funnel rollup writer's own day read, a background whole-day read
		// * with an EXACT watermark wait, distinct from the live-read surfaces above. (The visits
		// * rollup writer's twin, visit_rollup / CH_READ_VISIT_ROLLUP, went with its table.)
		database.CHFunnelDailySurface,
		// * (The dashboard rollup writer's twin, rollup_src / CH_READ_DASHBOARD_ROLLUP, went with
		// * dashboard_daily, PUL-17 Phase 2.)
		// * PUL-17: the "visitors right now" count every dashboard build reads (internal/api/
		// * chread_realtime.go).
		database.CHRealtimeSurface,
		// * PUL-17: the first counted pageview (internal/database/data_window.go).
		database.CHDataWindowSurface,
		// * PUL-17 Phase 2: page_daily's two readers on pulse.page_daily — the Pages trend and the
		// * decay watcher's per-site window.
		database.CHPageTrendsSurface, database.CHPageDecaySurface,
		// * PUL-17 Phase 2: the saved-funnel readers' stored days (stats, list, trends) on
		// * pulse.funnel_daily, their only store (internal/database/funnel_daily_ch.go).
		database.CHFunnelRollupSurface,
		// * (The previous bot filter's seven, CH_READ_CERBERUS_EVAL, _SWEEPS, _RECONCILE, _MONITORING,
		// * _SEED, _CONSOLE and _POPULATION, went with its code on 26-11-2026, Cerberus v2. A deployment
		// * that still sets them boots: only the surfaces listed here are resolved.)
		// * PUL-17: the Journeys tab's own reads (the Sankey, the entry points, the data window's
		// * Journeys floor) over the journey_* tables, their only store — distinct from
		// * CHJourneysSurface above, which is the producer's raw-event read. Held on whenever the
		// * journeys writer is installed (chjourneys.RequireReadsMatchWriter, below).
		database.CHJourneysReadSurface,
		// * PUL-17 (imported history on ClickHouse, internal/api/chread_imported.go): not a read
		// * surface of its own but the gate every surface's arm passes when its range merges
		// * imported days — "on" lets a ready copy (CH_IMPORT_MIRROR) be merged.
		api.CHImportedSurface,
		// * Phase 4 step 5: the identity anchor's database arm (ingest), Postgres `events` vs
		// * ClickHouse `pulse.events FINAL` (internal/database/identity_anchor.go).
		database.CHIdentityAnchorSurface,
		// * (The traffic baseline's history, traffic_baseline / CH_READ_TRAFFIC_BASELINE, went with
		// * the traffic watcher on 06-11-2026. A deployment that still sets the variable boots: only
		// * the surfaces listed here are resolved, so nothing reads it.)
		// * Phase 4 step 7 (§4A.14, "The funnels rollup kind after the cut"): the rollup writer's site
		// * discovery (internal/aggregator rollup_writer.go), which keeps running after the cut for
		// * the funnels kind.
		database.CHRollupDiscoverySurface}, editionCHReadSurfaces()...)
}
