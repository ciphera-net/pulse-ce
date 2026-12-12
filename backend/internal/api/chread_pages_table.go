package api

import (
	"context"
	"errors"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── PULSE-236 B1 — the Pages table on the ClickHouse read router ──────────────────────────────
//
// Plan: an internal note §9.1. GET
// /sites/:id/pages/table (GetPagesTableHandler) reads database.GetPagesTable on Postgres: HLL
// rollup visitors on an unfiltered rollup range, raw Postgres otherwise. On ClickHouse it gets
// its OWN statement rather than a card of the dashboard build: a Pages-table card in the shared
// build would add its cost to every dashboard build (the busiest site's is rebuilt every ~31 s)
// to serve a route measured at ~3 requests a day (05-10-2026).
//
// The arm tries, in order: per-day state for an UNFILTERED range (chdash.GetPagesTableDaystate —
// the dashboard's own day pin, so the two can never disagree about a day), then the raw build
// (chdash.GetPagesTableCH: ch_marks + one final statement, every filtered range lands here). Any
// error reaches routeRead, which serves the unchanged Postgres leaf and counts the reason. The
// trend (page_daily) stays the handler's separate Postgres read, whichever engine answered.

// CHPagesTableSurface is the CH_READ_<SURFACE> name this route registers — CH_READ_PAGES_TABLE.
const CHPagesTableSurface = "pages_table"

// chPagesTableEligible applies the SAME baseline rules every A6 list route applies
// (chListsEligible): engine configured and reachable, site allow-listed, any filter set compiles,
// and the dashboard's own range shapes (chPagesTableRangeEligible). No limit cap: neither arm goes
// through the shared build, both build at exactly the requested limit (≤ LimitMaxPages, enforced
// by the handler).
//
// Imported history (PUL-17): gate says what the CALLER's Postgres leaf merges. The Pages table's
// own leaf merges nothing (pagesTableGate: imported days in range no longer keep it off
// ClickHouse — the design's Phase 0); the API-key pages export (routedTopPagesWithVisitors) reads
// this table for a leaf that merges the import's page rows, which this table has no side for, so
// it stays on Postgres when they merge.
func chPagesTableEligible(ctx context.Context, cfg DashboardEngineConfig, db *database.Client, site *database.Site, siteID string, start, end time.Time, filters []database.DimensionFilter, gate importGate) bool {
	if cfg.Mode == "" || cfg.Mode == "postgres" || cfg.Client == nil {
		return false
	}
	// * PUL-16: ClickHouse being unavailable does NOT make a request ineligible (that silently
	// * served Postgres). An eligible request is routed to ClickHouse and, if it is down, fails
	// * with database.ErrClickHouseUnavailable (routeRead) — no Postgres fallback.
	if !siteEngineEligible(cfg, siteID) {
		return false
	}
	if len(filters) > 0 {
		if _, ok := compileDashboardFilter(filters, false); !ok {
			return false
		}
	}
	scope, err := db.LoadImportScope(ctx, site)
	if err != nil {
		return false
	}
	if !chPagesTableRangeEligible(start, end, filters, database.SiteLocation(site)) {
		return false
	}
	return decideImportedRead(ctx, gate, scope, start, end, database.PageFilters{Dimensions: filters}).ok
}

// chPagesTableRangeEligible is the table's range rule, the dashboard's two shapes over
// DASHBOARD_CH_MAX_RANGE: inside the cap always; over it UNFILTERED when per-day state may answer
// (PULSE-346, chOverRangeDaystateEligible), and FILTERED when the raw build may be tried
// (chOverRangeFilteredEligible, PUL-17 ruling Q5 Stage 1: a scan budget is configured and the set
// names no event_name, which the handler has already stripped). The guards that decide whether a
// filtered build over the cap may actually run need ClickHouse and run in the arm.
//
// 🔴 Before 20-11-2026 a filtered range over the cap had no rule here, so it was ineligible: the
// Postgres leaf, retired since the ingest cut, refused it and the Pages page showed its error card
// on every filter over Last 30 days, while the dashboard filtered the same way answered. The page
// scroll read beside it had been given this rule on 17-11-2026 (chPageScrollRangeEligible).
func chPagesTableRangeEligible(start, end time.Time, filters []database.DimensionFilter, loc *time.Location) bool {
	pf := database.PageFilters{Dimensions: filters}
	return chDashboardRangeEligible(start, end) ||
		chOverRangeDaystateEligible(start, end, pf, loc) ||
		chOverRangeFilteredEligible(start, end, pf, "day")
}

// pagesTableGate is the Pages table route's import gate: its leaf never merges.
var pagesTableGate = importGate{surface: CHPagesTableSurface, reads: []string{}}

// chPagesTableSurfaceCtx tags ctx with CHPagesTableSurface when this request is eligible, or
// returns it unchanged (the handler then runs the Postgres leaf exactly as before).
func chPagesTableSurfaceCtx(ctx context.Context, db *database.Client, site *database.Site, siteID string, start, end time.Time, filters []database.DimensionFilter) context.Context {
	if chPagesTableEligible(ctx, dashboardEngineConfig(), db, site, siteID, start, end, filters, pagesTableGate) {
		return analytics.WithRangeEnd(analytics.WithSurface(ctx, CHPagesTableSurface), end)
	}
	return analytics.WithIneligible(ctx, CHPagesTableSurface)
}

// chPagesTableArm builds the route's ClickHouse arm. The pod-wide CLICKHOUSE_LIVE_CONCURRENCY
// slot is held for the whole attempt (state merge and raw build alike), as the dashboard's own
// day-state and raw paths hold it.
func chPagesTableArm(router *chread.Client, site *database.Site, siteID string, start, end time.Time, filters []database.DimensionFilter, limit int) func(context.Context) ([]*database.PageTableRow, error) {
	return pagesTableArmWith(router, site, siteID, start, end, filters, limit, pagesTableRawBuild)
}

// pagesTableRawRead is the table's raw build as the arm calls it, a parameter so a test can prove
// the guards around it without a ClickHouse (chdash.GetPagesTableCH in production).
type pagesTableRawRead func(ctx context.Context, cc *chdash.Client, in database.TodaySinglePassInput, snapshotAt time.Time, watermarkBudget time.Duration, where string, args []any, limit int) ([]*database.PageTableRow, error)

// pagesTableRawBuild is the production pagesTableRawRead.
func pagesTableRawBuild(ctx context.Context, cc *chdash.Client, in database.TodaySinglePassInput, snapshotAt time.Time, watermarkBudget time.Duration, where string, args []any, limit int) ([]*database.PageTableRow, error) {
	return cc.GetPagesTableCH(ctx, in, snapshotAt, watermarkBudget, where, args, limit)
}

// pagesTableDaystate is the table's per-day-state read (chdash.Client.GetPagesTableDaystate),
// swappable only by a test in this package so what the arm does when state cannot answer can be
// proven without a ClickHouse.
var pagesTableDaystate = func(ctx context.Context, cc *chdash.Client, siteID, tz string, loc *time.Location, start, end time.Time, limit int, openDayMode string) ([]*database.PageTableRow, error) {
	return cc.GetPagesTableDaystate(ctx, siteID, tz, loc, start, end, limit, openDayMode)
}

// pagesTableArmWith is chPagesTableArm over a given raw build.
func pagesTableArmWith(router *chread.Client, site *database.Site, siteID string, start, end time.Time, filters []database.DimensionFilter, limit int, raw pagesTableRawRead) func(context.Context) ([]*database.PageTableRow, error) {
	filter := chListFilterOrNil(database.PageFilters{Dimensions: filters})
	return func(ctx context.Context) ([]*database.PageTableRow, error) {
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

		in := buildTodaySinglePassInputForCH(site, siteID, start, end, "", limit, site.HideUnknownLocations)

		// The dashboard's own rule for which ranges per-day state answers (daystateShapeEligible:
		// DASHBOARD_CH_DAYSTATE not off, no filters, and never Today alone, which stays on the raw
		// build), so this table and the dashboard's Pages card read the same source for the same
		// range. Imported history changes nothing here (this table never merges it; the export that
		// would have needed it is refused by chPagesTableEligible); interval "day" is a placeholder
		// (this route has no series).
		dsCfg := daystateEngineConfig()
		var stateErr error
		if daystateShapeEligible(dsCfg, database.PageFilters{Dimensions: filters}, true, "day", start, end, in.Loc) {
			rows, dsErr := pagesTableDaystate(chCtx, cc, siteID, in.Timezone, in.Loc, start, end, limit, daystateOpenDayMode(dsCfg))
			if dsErr == nil {
				return rows, nil
			}
			if !errors.Is(dsErr, chdash.ErrDaystateIneligible) {
				return nil, dsErr
			}
			stateErr = dsErr
		}
		// Over DASHBOARD_CH_MAX_RANGE an UNFILTERED range is per-day state's (above, PULSE-346); with
		// no answer there it has none here either (the shared build's own rule,
		// errSharedBuildOverRange, saying when the day-state builder has still to build its days:
		// daystateUnservedError). A FILTERED range over the cap is the dashboard's filtered raw
		// build (chOverRangeFilteredEligible) and runs under its two guards, as the page scroll read
		// does (chPagesListArm): the scan guard on the row versions in range before anything is
		// staged, then the build's own filtered row guard, whose refusal over the cap becomes
		// errFilteredOverBudget (filteredOverRangeBuildError). With no scan budget configured the
		// shape is off.
		overRange := !chStatsRangeEligible(start, end)
		if overRange && (filter == nil || dashboardCHFilteredMaxScanRows.Load() <= 0) {
			return nil, daystateUnservedError(stateErr, in)
		}
		if overRange {
			// One full read of the range: the handler strips event_name and the route takes no
			// event condition.
			if err := chFilteredOverRangeScanGuard(chCtx, cc, siteID, start, end, 1); err != nil {
				return nil, err
			}
		}

		var where string
		var args []any
		if filter != nil {
			where, args = filter.Where, filter.Args
		}
		rows, err := raw(chCtx, cc, in, database.ReadSnapshotAt(chCtx), watermarkBudget, where, args, limit)
		if overRange {
			err = filteredOverRangeBuildError(err)
		}
		return rows, err
	}
}

// chPageScrollEligible is chPagesTableEligible for the page scroll read. Its baseline is the
// table's: the engine on, the site allowed, the filter compiling, the import gate of a leaf that
// merges nothing. Its range rule is not. The read's filter always carries `page is <path>`, so
// per-day state (which refuses every filter) can never answer it, and over DASHBOARD_CH_MAX_RANGE
// it is the filtered shape every list and the dashboard already admit to the raw build
// (chOverRangeFilteredEligible, PUL-17 ruling Q5 Stage 1): the two guards that decide whether the
// read may actually run need ClickHouse and run in the arm (chPagesListArm). Without this a page's
// scroll depth had no answer on any range over the cap, where the dashboard filtered to the same
// page has one.
func chPageScrollEligible(ctx context.Context, cfg DashboardEngineConfig, db *database.Client, site *database.Site, siteID string, start, end time.Time, filters []database.DimensionFilter) bool {
	if cfg.Mode == "" || cfg.Mode == "postgres" || cfg.Client == nil {
		return false
	}
	if !siteEngineEligible(cfg, siteID) {
		return false
	}
	if _, ok := compileDashboardFilter(filters, false); !ok {
		return false
	}
	if !chPageScrollRangeEligible(start, end, filters) {
		return false
	}
	scope, err := db.LoadImportScope(ctx, site)
	if err != nil {
		return false
	}
	return decideImportedRead(ctx, pagesTableGate, scope, start, end, database.PageFilters{Dimensions: filters}).ok
}

// chPageScrollRangeEligible is the page scroll read's range rule: inside DASHBOARD_CH_MAX_RANGE
// always, over it when the filtered raw build may be tried (a scan budget is configured and the
// filter set names no event_name, which the handler has already stripped).
func chPageScrollRangeEligible(start, end time.Time, filters []database.DimensionFilter) bool {
	return chDashboardRangeEligible(start, end) || chOverRangeFilteredEligible(start, end, database.PageFilters{Dimensions: filters}, "day")
}

// chPageScrollSurfaceCtx is chPagesTableSurfaceCtx with the scroll read's own eligibility: tagged
// with CHPagesTableSurface when eligible, marked ineligible otherwise.
func chPageScrollSurfaceCtx(ctx context.Context, db *database.Client, site *database.Site, siteID string, start, end time.Time, filters []database.DimensionFilter) context.Context {
	if chPageScrollEligible(ctx, dashboardEngineConfig(), db, site, siteID, start, end, filters) {
		return analytics.WithRangeEnd(analytics.WithSurface(ctx, CHPagesTableSurface), end)
	}
	return analytics.WithIneligible(ctx, CHPagesTableSurface)
}

// chPagesListArm builds the ClickHouse arm of the Pages list's hours and scroll reads
// (chdash.GetPageHoursCH, chdash.GetPageScrollCH), run under CHPagesTableSurface like the table:
// the same per-attempt budget, live-concurrency slot and request snapshot as chPagesTableArm, and
// the filter compiled the same way (chListFilterOrNil). Their Postgres leaf is
// database.PagesListNotOnPostgres.
//
// Both reads are raw over the range. Over DASHBOARD_CH_MAX_RANGE:
//   - the hours read (overRangeFiltered false) has no answer, errSharedBuildOverRange. It is only
//     ever asked for one day, so this is a refusal nothing reaches.
//   - the scroll read (overRangeFiltered true) is a FILTERED raw read, and runs under the two
//     guards the dashboard's filtered build runs under (sharedBuildOrDirect): the scan guard on the
//     row versions in range before anything is staged, then the read's own filtered row guard,
//     whose refusal becomes errFilteredOverBudget (filteredOverRangeBuildError). Either refusal is
//     "no answer for this shape", never a ClickHouse failure. With no scan budget configured the
//     shape is off: errSharedBuildOverRange, as the dashboard answers it.
func chPagesListArm[T any](router *chread.Client, site *database.Site, siteID string, start, end time.Time, filters []database.DimensionFilter, overRangeFiltered bool,
	read func(ctx context.Context, cc *chdash.Client, in database.TodaySinglePassInput, snapshotAt time.Time, watermarkBudget time.Duration, where string, args []any) (T, error)) func(context.Context) (T, error) {
	filter := chListFilterOrNil(database.PageFilters{Dimensions: filters})
	return func(ctx context.Context) (T, error) {
		var zero T
		cc := router.CHClient()
		if cc == nil {
			return zero, errCHReadRouterUnavailable
		}
		overRange := !chStatsRangeEligible(start, end)
		if overRange && (!overRangeFiltered || filter == nil || dashboardCHFilteredMaxScanRows.Load() <= 0) {
			return zero, errSharedBuildOverRange
		}
		timeout, watermarkBudget := chListArmTimeout()
		chCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()

		release, err := acquireDashboardCHLiveSlot(chCtx)
		if err != nil {
			return zero, err
		}
		defer release()

		if overRange {
			// One full read of the range: the filter set carries no event condition (the handler
			// strips event_name, and this route takes dimension filters only).
			if err := chFilteredOverRangeScanGuard(chCtx, cc, siteID, start, end, 1); err != nil {
				return zero, err
			}
		}

		in := buildTodaySinglePassInputForCH(site, siteID, start, end, "", 0, site.HideUnknownLocations)
		var where string
		var args []any
		if filter != nil {
			where, args = filter.Where, filter.Args
		}
		out, err := read(chCtx, cc, in, database.ReadSnapshotAt(chCtx), watermarkBudget, where, args)
		if overRange {
			err = filteredOverRangeBuildError(err)
		}
		return out, err
	}
}
