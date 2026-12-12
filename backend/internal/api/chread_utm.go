package api

import (
	"context"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── PULSE-236 — the standalone UTM dimension breakdown on the ClickHouse read router ──────────
//
// Plan: an internal note §1.5 /
// an internal note §1.5. GetUTMDimensionStats
// (database.Client, stats_utm.go) answers utm_source/utm_medium/utm_campaign for the public
// API's /breakdown (publicv1_breakdown.go) and the site export's UTM tables
// (site_export_tables.go's utmFetch) — its only two callers. Both already tag their ctx with
// their own Track G consumer surface (WithCHConsumer, chread_consumers.go) before reaching here,
// so this file reads that tag back (chConsumer) rather than registering a THIRD surface name:
// routing one Postgres leaf under "public_api" or "export" independently is exactly what every
// other Track G call in chread_consumers.go already does. A UTM dimension has no card of the
// shared build to extract (utm_dimension_ch_sql.go's own doc comment: its population differs
// from the Campaigns card's, so it is its own statement, never a card of that one), so it is
// wired at its own two call sites with database.RouteRead — chread_pages_table.go's handler-level
// shape, not chread_consumers.go's routedList (which always extracts from
// *database.TodayDashboard).

// chUTMDimensionEligible applies chPagesTableEligible's identical baseline rules: engine
// configured and reachable, site allow-listed, any filter set compiles, no imported history in
// range, and this read's own range rule (chUTMRangeEligible). No limit cap of its own — unlike chListLimitEligible's
// cap (sized to the shared build's own fixed-size card), this never touches the shared build and
// reads exactly the requested limit, like the Pages table.
//
// Imported history (PUL-17): the Postgres leaf merges the import's rows carrying this UTM tag; this
// arm is its own statement with no imported side, so a range where they merge stays on Postgres,
// counted "unsupported"; any other range (no imported day, a filter, an import whose rows carry no
// tag) is served here.
func chUTMDimensionEligible(ctx context.Context, cfg DashboardEngineConfig, db *database.Client, site *database.Site, siteID, dimension string, start, end time.Time, pf database.PageFilters) bool {
	if cfg.Mode == "" || cfg.Mode == "postgres" || cfg.Client == nil {
		return false
	}
	// * PUL-16: ClickHouse being unavailable does NOT make a request ineligible (that silently
	// * served Postgres). An eligible request is routed to ClickHouse and, if it is down, fails
	// * with database.ErrClickHouseUnavailable (routeRead) — no Postgres fallback.
	if !siteEngineEligible(cfg, siteID) {
		return false
	}
	if len(pf.Dimensions) > 0 {
		if _, ok := compileDashboardFilter(pf.Dimensions, pf.Any); !ok {
			return false
		}
	}
	scope, err := db.LoadImportScope(ctx, site)
	if err != nil {
		return false
	}
	if !chUTMRangeEligible(start, end) {
		return false
	}
	surface, _ := chConsumer(ctx)
	return decideImportedRead(ctx, importGate{surface: surface, reads: []string{dimension}}, scope, start, end, pf).ok
}

// chUTMRangeEligible is the breakdown's range rule: inside DASHBOARD_CH_MAX_RANGE always, and over it, filtered or
// not, when the scan budget is configured (DASHBOARD_CH_FILTERED_MAX_SCAN_ROWS). No per-day state answers this
// statement: its population is one UTM column's values on ANY event, and ds_campaign's needs utm_source on every row
// (this file's header; utm_dimension_ch_sql.go). So over the cap the raw statement itself runs, under the dashboard's
// two guards in the arm (utmDimensionArmWith): the scan guard on the row versions in range, then the build's own row
// guard. A budget of zero leaves a range over the cap ineligible, as before.
//
// 🔴 Until 20-11-2026 a range over the cap had no rule here: the retired Postgres leaf refused it, and every campaign
// breakdown over 31 days failed for connected assistants (MCP), the public API's /breakdown and the export's UTM
// tables, while 30 days answered (an internal note, "Found beside it").
func chUTMRangeEligible(start, end time.Time) bool {
	return chDashboardRangeEligible(start, end) || dashboardCHFilteredMaxScanRows.Load() > 0
}

// chUTMDimensionSurfaceCtx tags ctx with the CALLER's own Track G consumer surface (chConsumer —
// "public_api" or "export") when eligible, else marks it Postgres-only (analytics.WithIneligible,
// counted by routeRead) so the Postgres leaf runs exactly as before. A ctx carrying no consumer tag at all (a caller outside Track G, or a test)
// is never routed, same as every chConsumer* helper in chread_consumers.go.
func chUTMDimensionSurfaceCtx(ctx context.Context, db *database.Client, site *database.Site, siteID, dimension string, start, end time.Time, pf database.PageFilters) (context.Context, bool) {
	surface, ok := chConsumer(ctx)
	if !ok {
		return chIneligibleConsumer(ctx, surface, false), false
	}
	if !chUTMDimensionEligible(ctx, dashboardEngineConfig(), db, site, siteID, dimension, start, end, pf) {
		return chIneligibleConsumer(ctx, surface, true), false
	}
	return tagConsumer(ctx, surface, end), true
}

// chUTMDimensionArm builds the route's ClickHouse arm for one standalone UTM dimension.
func chUTMDimensionArm(router *chread.Client, site *database.Site, siteID, dimension string, start, end time.Time, pf database.PageFilters, limit int) func(context.Context) ([]*database.UTMStat, error) {
	return utmDimensionArmWith(router, site, siteID, dimension, start, end, pf, limit, utmDimensionRawBuild)
}

// utmDimensionRawRead is the breakdown's raw build as the arm calls it, a parameter so a test can prove the guards
// around it without a ClickHouse (chdash.GetUTMDimensionCH in production).
type utmDimensionRawRead func(ctx context.Context, cc *chdash.Client, in database.TodaySinglePassInput, dimension string, snapshotAt time.Time, watermarkBudget time.Duration, where string, args []any, events []database.EventCondition, limit int) ([]*database.UTMStat, error)

// utmDimensionRawBuild is the production utmDimensionRawRead.
func utmDimensionRawBuild(ctx context.Context, cc *chdash.Client, in database.TodaySinglePassInput, dimension string, snapshotAt time.Time, watermarkBudget time.Duration, where string, args []any, events []database.EventCondition, limit int) ([]*database.UTMStat, error) {
	return cc.GetUTMDimensionCH(ctx, in, dimension, snapshotAt, watermarkBudget, where, args, events, limit)
}

// utmDimensionArmWith is chUTMDimensionArm over a given raw build. Over DASHBOARD_CH_MAX_RANGE the build runs under the
// dashboard's two guards, as the Pages table's filtered long range does (pagesTableArmWith): the scan guard on the row
// versions in range first (one full read, and one more per event condition: each is a subquery over the range),
// before anything is staged; then the build's own row guard, whose refusal over the cap becomes errFilteredOverBudget
// (filteredOverRangeBuildError). Inside the cap the build runs as it always did, its row guard a 422.
func utmDimensionArmWith(router *chread.Client, site *database.Site, siteID, dimension string, start, end time.Time, pf database.PageFilters, limit int, raw utmDimensionRawRead) func(context.Context) ([]*database.UTMStat, error) {
	filter := chListFilterOrNil(database.PageFilters{Dimensions: pf.Dimensions, Any: pf.Any})
	return func(ctx context.Context) ([]*database.UTMStat, error) {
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

		overRange := !chDashboardRangeEligible(start, end)
		if overRange {
			if err := chFilteredOverRangeScanGuard(chCtx, cc, siteID, start, end, 1+len(pf.Events)); err != nil {
				return nil, err
			}
		}

		in := buildTodaySinglePassInputForCH(site, siteID, start, end, "", limit, site.HideUnknownLocations)
		var where string
		var args []any
		if filter != nil {
			where, args = filter.Where, filter.Args
		}
		rows, err := raw(chCtx, cc, in, dimension, database.ReadSnapshotAt(chCtx), watermarkBudget, where, args, pf.Events, limit)
		if overRange {
			err = filteredOverRangeBuildError(err)
		}
		return rows, err
	}
}

// routedUTMDimensionStats runs GetUTMDimensionStats through the router under the caller's own
// Track G consumer surface when eligible, else pgLeaf alone — db is typed `any` (the caller's own
// store interface, PublicBreakdownStore or SiteExportStore) and resolved to a *database.Client
// here exactly as chConsumerDB does for every other routedXxx helper, so a test's hand-written
// store is simply never routed.
func routedUTMDimensionStats(ctx context.Context, db any, site *database.Site, start, end time.Time, pf database.PageFilters, limit int, dimension string,
	pgLeaf func(context.Context) ([]*database.UTMStat, error)) ([]*database.UTMStat, error) {
	cdb, ok := chConsumerDB(db)
	if !ok {
		if pf.HasEvents() {
			return nil, errEventFilterOnPostgres
		}
		return pgOnlyRead(chIneligibleConsumer(ctx, "", false), pgLeaf)
	}
	routed, eligible := chUTMDimensionSurfaceCtx(ctx, cdb, site, site.ID, dimension, start, end, pf)
	if !eligible && pf.HasEvents() {
		// Event conditions have no Postgres form (design 15-11-2026-event-and-outbound-link-filter-design.md
		// §6.3): a read ClickHouse cannot take is refused, never answered with the conditions left out.
		return nil, errEventFilterOnPostgres
	}
	return routeReadForPage(routed, pf, pgLeaf, chUTMDimensionArm(chReadRouter(), site, site.ID, dimension, start, end, pf, limit))
}
