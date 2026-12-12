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

// ─── PULSE-282 Track A5/A13 — the time-series routes on the ClickHouse read router ─────────────
//
// Plan: an internal note §3 Track A (A5/A13 rows, §1.4's
// own table entries). GetDailyStatsHandler (stats.go) is the ONE handler behind BOTH routes —
// `GET /sites/:id/daily` (member, A5's Peak Hours heatmap reads it at interval=hour) and
// `GET /public/sites/:id/daily` (the anonymous share surface, A13 — RegisterPublicShareRoutes
// wires the identical handler, cmd/server/main.go's PublicShareRoutes.Daily) — so wiring this one
// handler onto the router covers both surfaces in one change. clampPublicScopedInterval
// (public_surface.go) already forces a public-scoped call to interval=day before this file ever
// sees it, so A13 never reaches this arm at interval=hour.
//
// F4 reuse: like Track A6's full-list routes (chread_lists.go), a series request reads (or
// builds into) the SAME chdash.SharedBuildStore entry the dashboard build and the A6 list routes
// already share for the identical (site, range, filters, live) — chdash.SharedBuild.
// SeriesForInterval is the accessor this file reads, never TodayDashboard.DailyStats directly
// (see assembleCHDashboardResponse's own doc comment in dashboard_engine.go for why: DailyStats
// reflects whichever caller's OWN Interval happened to trigger — or win the singleflight race to
// trigger — the underlying build, which is NOT necessarily this caller's own interval once a
// build is shared across readers that want different grains. SeriesHour/SeriesDay are populated
// UNCONDITIONALLY by the statement regardless of which caller built it — today_single_pass.go's
// own doc comment — so they are the only fields on a SHARED build safe to read back by name).

// CHSeriesSurface is the CH_READ_<SURFACE> name this track registers — CH_READ_SERIES.
const CHSeriesSurface = "series"

// chSeriesEligible applies the same baseline rules chListsEligible/chDashboardEligible already
// apply (engine configured and reachable, this site allow-listed) to every interval, then
// branches:
//
//   - "week"/"month" have no card on the raw single-pass statement at all — chSeriesWeekMonth
//     DaystateEligible's own doc comment — so these two are eligible ONLY through per-day state,
//     never through chread.Eligible/chDashboardRangeEligible below (which both exist to bound
//     the RAW build this branch never attempts).
//   - every other interval keeps its original rule: any filter set compiles, chread.Eligible's
//     own interval check (hour|day|minute — the grains the statement's "series"/"series_day"/
//     "series_minute" cards cover; the minute card is built only on request,
//     TodaySinglePassInput.WantsMinuteSeries, PUL-16 Phase 2) and chDashboardRangeEligible's own
//     range/raw-only gate (dashboard_engine_range.go) — A5/A13 reuse the IDENTICAL statement the
//     dashboard build does, so they are eligible for exactly the ranges that statement is, never
//     more (a multi-day Peak Hours/share request beyond DASHBOARD_CH_MAX_RANGE that per-day state
//     cannot answer is still Postgres-only, exactly like an over-range dashboard build).
//
// scope is the caller's ALREADY-LOADED *database.ImportScope (GetDailyStatsHandler calls
// importScope(c, db, site) for its own `imported` provenance field before this call ever runs) —
// reused here rather than a second db.LoadImportScope round trip, unlike chListsEligible (whose
// own doc comment explains why ITS callers cannot always assume one is already loaded). site is
// carried alongside siteID (site.ID, redundant with it like every other *SurfaceCtx helper in
// this package) only for the week/month branch's own need of the site's timezone/location.
func chSeriesEligible(ctx context.Context, cfg DashboardEngineConfig, db *database.Client, site *database.Site, siteID string, start, end time.Time, interval string, pf database.PageFilters, scope *database.ImportScope) bool {
	ok, _ := chSeriesGate(ctx, CHSeriesSurface, cfg, db, site, siteID, start, end, interval, pf, scope)
	return ok
}

// chSeriesGate is chSeriesEligible with the request's imported-history merge (PUL-17,
// chread_imported.go). Only a day, week or month series merges imported days (the Postgres leaf's
// seriesMergesImported); an hour or minute series merges nothing, so imported days in its range
// no longer keep it off ClickHouse at all.
func chSeriesGate(ctx context.Context, surface string, cfg DashboardEngineConfig, db *database.Client, site *database.Site, siteID string, start, end time.Time, interval string, pf database.PageFilters, scope *database.ImportScope) (bool, importDecision) {
	if cfg.Mode == "" || cfg.Mode == "postgres" || cfg.Client == nil {
		return false, importDecision{}
	}
	// * PUL-16: ClickHouse being unavailable does NOT make a request ineligible (that silently
	// * served Postgres). An eligible request is routed to ClickHouse and, if it is down, fails
	// * with database.ErrClickHouseUnavailable (routeRead) — no Postgres fallback.
	if !siteEngineEligible(cfg, siteID) {
		return false, importDecision{}
	}
	gate := mergingGate(surface)
	if interval != "day" && interval != "week" && interval != "month" {
		gate.reads = []string{} // an hour or minute bucket cannot hold an imported day
	}
	if interval == "week" || interval == "month" {
		if !chSeriesWeekMonthDaystateEligible(site, start, end, pf, nil) {
			return false, importDecision{}
		}
		d := decideImportedRead(ctx, gate, scope, start, end, pf)
		return d.ok, d
	}
	if !pf.Empty() {
		if _, ok := compilePageFilter(pf); !ok {
			return false, importDecision{}
		}
	}
	if !chread.Eligible(chread.EligibilityInput{Interval: interval}) {
		return false, importDecision{}
	}
	// PULSE-346: a range over the cap is admitted when per-day state may answer it (no site: no).
	var loc *time.Location
	if site != nil {
		loc = database.SiteLocation(site)
	}
	// PUL-17 (ruling Q5, Stage 1): a filtered one when the raw build's guards admit it (they run
	// in the build; a refusal is errFilteredOverBudget, the Postgres leaf through the router).
	if !chOverRangeDaystateEligible(start, end, pf, loc) &&
		!chOverRangeFilteredEligible(start, end, pf, interval) &&
		!chDashboardRangeEligible(start, end) {
		return false, importDecision{}
	}
	d := decideImportedRead(ctx, gate, scope, start, end, pf)
	return d.ok, d
}

// chSeriesWeekMonthDaystateEligible is week/month's own eligibility rule: day-state alone, never
// the raw build (chSeriesEligible's own doc comment on why these two never reach chread.Eligible/
// chDashboardRangeEligible). Day-state mode must be "on" and reachable; unfiltered ALWAYS
// (daystateRangeShapeOK's identical rule — never merges a filtered read, regardless of whether
// the filter compiles, unlike the raw build's hour/day branch above); and a WHOLE site-local-day
// range (daystateWholeDays). Imported history is no longer this function's concern: chSeriesGate
// decides it (decideImportedRead), so a scope passed here must be nil — kept in the signature
// only for its existing callers. Every individual day in range
// must then ALSO be eligible from state, which pinDaystateDays itself enforces at read time
// (ErrDaystateIneligible falls back to Postgres through the router, with no raw arm to try
// first) — this function only checks the request's SHAPE, exactly like daystateRangeShapeOK's
// own "pure half" split.
func chSeriesWeekMonthDaystateEligible(site *database.Site, start, end time.Time, pf database.PageFilters, scope *database.ImportScope) bool {
	if site == nil {
		return false
	}
	dsCfg := daystateEngineConfig()
	if daystateMode(dsCfg) != "on" || !sharedBuildDaystateAvailable(dsCfg.Client) {
		return false
	}
	if !pf.Empty() {
		return false
	}
	if scope.Span(start, end) != nil {
		return false // a caller that still passes a scope keeps the old refusal
	}
	in := buildTodaySinglePassInputForCH(site, site.ID, start, end, "", 0, false)
	return daystateWholeDays(start, end, in.Loc, time.Now())
}

// chSeriesSurfaceCtx tags ctx with CHSeriesSurface when this exact request is eligible
// (chSeriesEligible) — an ineligible request's ctx is returned UNCHANGED, invisible to the router
// by construction (analytics.WithSurface's own doc comment): it runs the Postgres leaf
// (GetTimeSeriesStats) exactly as it always has. Also tags ctx with this request's own range end
// (analytics.WithRangeEnd, PULSE-291 part B) — chStatsSurfaceCtx's own identical addition.
func chSeriesSurfaceCtx(ctx context.Context, db *database.Client, site *database.Site, siteID string, start, end time.Time, interval string, pf database.PageFilters, scope *database.ImportScope) context.Context {
	if ok, d := chSeriesGate(ctx, CHSeriesSurface, dashboardEngineConfig(), db, site, siteID, start, end, interval, pf, scope); ok {
		return d.attach(analytics.WithRangeEnd(analytics.WithSurface(ctx, CHSeriesSurface), end))
	}
	return analytics.WithIneligible(ctx, CHSeriesSurface)
}

// chSeriesArmTimeout is chEventPropertiesArmTimeout's identical shape, reused by name — every
// router surface built in this package shares ONE configured timeout/watermark-budget pair, the
// dashboard engine's own (dashboard_engine.go's DashboardEngineConfig.CHTimeout/WatermarkBudget).
func chSeriesArmTimeout() (timeout, watermarkBudget time.Duration) {
	return chEventPropertiesArmTimeout()
}

// errCHSeriesUnsupportedInterval guards an interval chSeriesEligible should already have refused
// (chread.Eligible's own "hour"|"day"|"minute" set) — unreachable from a real request, since routeRead
// only ever invokes this arm when the ctx was tagged, which chSeriesSurfaceCtx only does for an
// eligible interval. Kept as a defensive, never-silent failure rather than returning an empty
// series that would read as "no data" instead of "this interval cannot be answered here", per
// this codebase's "no silent failures" principle.
var errCHSeriesUnsupportedInterval = errors.New("chread: series arm invoked with an interval other than \"hour\", \"day\" or \"minute\"")

// chSeriesArm builds surface "series"' ClickHouse arm: read the F4 shared build for (siteID,
// start, end, filters, live=false — a series route is never the live `?minutes=` view,
// chDashboardRangeEligible's own raw-only gate already excludes that shape) or build it fresh
// through sharedBuildOrDirect (the SAME seam the dashboard build and chListArm both go through),
// then extract this request's own grain via chdash.SharedBuild.SeriesForInterval — never
// TodayDashboard.DailyStats, which may belong to a DIFFERENT caller's interval on a shared build
// (this file's own header comment). minLimit is 0: the series cards carry no limit_n of their
// own (today_single_pass.go: "SeriesHour is filled UNCONDITIONALLY... regardless of in.Interval"),
// so this reader never needs to escalate a build past whatever floor GetOrBuild already applies
// for every caller (chdash.SharedBuildListLimit) — passing 0 only means a build this reader
// triggers never escalates FURTHER on its own account, which is correct: a series-only reader has
// no list card of its own to size.
func chSeriesArm(router *chread.Client, site *database.Site, siteID string, start, end time.Time, interval string, pf database.PageFilters) func(context.Context) ([]*database.DailyStat, error) {
	if interval == "week" || interval == "month" {
		return chSeriesWeekMonthArm(router, site, siteID, start, end, interval)
	}
	filter := chListFilterOrNil(pf)
	return func(ctx context.Context) ([]*database.DailyStat, error) {
		if interval != "hour" && interval != "day" && interval != "minute" {
			return nil, errCHSeriesUnsupportedInterval
		}
		cc := router.CHClient()
		if cc == nil {
			return nil, errCHReadRouterUnavailable
		}
		cfg := dashboardEngineConfig()
		timeout, watermarkBudget := chSeriesArmTimeout()
		chCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()

		// The pod-wide CLICKHOUSE_LIVE_CONCURRENCY gate is acquired INSIDE sharedBuildOrDirect,
		// around the build closure only — a cache hit or a singleflight follower on this route's
		// own (site, range, filters) key never touches it (sharedBuildOrDirect's own doc comment).

		in := buildTodaySinglePassInputForCH(site, siteID, start, end, interval, 0, site.HideUnknownLocations)
		// PULSE-338: this grain alone from a cached build or per-day state, before any full build
		// (chread_card_daystate.go).
		if series, ok := narrowCardRead(chCtx, cfg, cc, "series", siteID, in, interval, pf,
			func(sb *chdash.SharedBuild) []*database.DailyStat { return sb.SeriesForInterval(interval) },
			func(ctx context.Context, nin database.TodaySinglePassInput, openDayMode string) ([]*database.DailyStat, error) {
				return seriesDaystate(ctx, cc, nin, interval, openDayMode)
			}); ok {
			return series, nil
		}
		snapshotAt := database.ReadSnapshotAt(chCtx)
		sb, err := sharedBuildOrDirect(chCtx, cfg, cc, siteID, in, snapshotAt, watermarkBudget, filter, pf, false, sharedBuildDaystateFirst)
		if err != nil {
			return nil, err
		}
		return sb.SeriesForInterval(interval), nil
	}
}

// seriesWeekMonthDaystate is the week/month series' per-day-state read
// (chdash.Client.GetSeriesWeekMonthDaystate), swappable only by a test in this package.
var seriesWeekMonthDaystate = func(ctx context.Context, cc *chdash.Client, in database.TodaySinglePassInput, interval, openDayMode string) ([]*database.DailyStat, error) {
	return cc.GetSeriesWeekMonthDaystate(ctx, in, interval, openDayMode)
}

// chSeriesWeekMonthArm builds the week/month series' day-state-only arm — handover 35 §1.5's own
// instruction. These two grains have no raw single-pass card at all (chSeriesEligible's own doc
// comment), so there is nothing to fall through to INSIDE this arm: any day-state failure returns
// straight up to routeRead, an ineligible range as errSharedBuildOverRange (daystateUnservedError),
// which the router counts as daystate_ineligible and answers with the unchanged Postgres leaf before
// the ingest cut and a refusal after it — the SAME "no silent failures, counted fallback" contract
// every other surface's arm already carries. acquireDashboardCHLiveSlot is
// taken around the day-state read itself, exactly as narrowCardRead's own identical gate does for
// the hour/day card readers (dashboard_engine_daystate.go's own doc comment: "the day-state read
// itself is gated by the SAME pod-wide acquireDashboardCHLiveSlot").
func chSeriesWeekMonthArm(router *chread.Client, site *database.Site, siteID string, start, end time.Time, interval string) func(context.Context) ([]*database.DailyStat, error) {
	return func(ctx context.Context) ([]*database.DailyStat, error) {
		cc := router.CHClient()
		if cc == nil {
			return nil, errCHReadRouterUnavailable
		}
		timeout, _ := chSeriesArmTimeout()
		chCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()

		release, err := acquireDashboardCHLiveSlot(chCtx)
		if err != nil {
			return nil, err
		}
		defer release()

		dsCfg := daystateEngineConfig()
		in := buildTodaySinglePassInputForCH(site, siteID, start, end, interval, 0, site.HideUnknownLocations)
		in.Imported = importedMergeFrom(ctx) // PUL-17: the gate's merge, nil when nothing merges
		if err := importedErrFrom(ctx); err != nil {
			return nil, err // the gate's generation lookup failed: a classified ClickHouse error
		}
		series, err := seriesWeekMonthDaystate(chCtx, cc, in, interval, daystateOpenDayMode(dsCfg))
		if errors.Is(err, chdash.ErrDaystateIneligible) {
			// * Per-day state is these grains' only ClickHouse answer, so a range it cannot serve is the
			// * shared build's over-range case (errSharedBuildOverRange, class daystate_ineligible): the
			// * router serves the Postgres leaf before the ingest cut and refuses after it, saying when
			// * the builder has still to build the range's days (daystateUnservedError). Returned bare,
			// * the router classed it "other" and the route answered 500.
			return nil, daystateUnservedError(err, in)
		}
		return series, err
	}
}
