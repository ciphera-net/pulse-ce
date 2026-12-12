package api

import (
	"context"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── PULSE-282 Track A10 — goal counts on the ClickHouse read router ─────────────────────────────
//
// Plan: an internal note §3 Track A (A10 row, §1.4's A10
// table entry: "existing (goals card)", constraint "native vs imported split in the wire shape").
// GetGoalCounts is already a card of the dashboard statement (today_single_pass_ch_sql.go's
// `g_out`/goal card), but UNLIKE every A6/A7 card it is bound by its OWN statement parameter,
// GoalsLimit — never limit_n (chdash.SharedBuild.GoalCounts' own doc comment: "GoalsLimit, always
// 100 ... No lane needs that today"). This file is that lane.
//
// 🔑 GoalsLimit is chGoalsBuiltLimit (LimitMaxPages, 1,000) on EVERY ClickHouse build
// (buildTodaySinglePassInputForCH, dashboard_engine.go), and a request for at most that many rows
// is served exactly, truncated from the build down to its own limit. PUL-17 (09-10-2026): it was
// 100, and the growth report's goals ranking (1,000 rows) read Postgres. The goal card computes
// every event name's count and visitors before `goals_limit` cuts its OUTPUT (today_single_pass_ch_sql.go
// g_out, and day-state's MergeGoalsSQL), so building at 1,000 costs no extra scan, only rows a site
// with more than 100 custom event names returns. The dashboard keeps its own 100-row goals card
// (dashboardGoalRows), as the per-card Postgres path always served.

// CHGoalsSurface is the CH_READ_<SURFACE> name this track registers — CH_READ_GOALS.
const CHGoalsSurface = "goals"

// chGoalsBuiltLimit is the GoalsLimit every ClickHouse dashboard build is made at — the most any
// goals reader asks for (the growth report's 1,000-row ranking; ParseLimit's ceiling).
const chGoalsBuiltLimit = LimitMaxPages

// dashboardGoalRows is the dashboard response's goals card: the 100 rows the per-card Postgres path
// (GetGoalCounts at 100) has always served, kept when the build carries more.
const dashboardGoalRows = 100

// chGoalsLimitEligible is this file's one lane-specific guard, isolated as its own pure function
// so it carries its own boundary-value unit test (chread_goals_test.go) with no ClickHouse or
// Postgres fixture needed at all: a request for more than chGoalsBuiltLimit rows cannot be
// answered exactly by a build whose GoalCounts card is made at chGoalsBuiltLimit (this file's
// header comment) and must be ineligible, never silently short-served.
func chGoalsLimitEligible(limit int) bool {
	return limit <= chGoalsBuiltLimit
}

// chGoalsEligible applies the SAME baseline rules chCampaignsEligible/chListsEligible already
// apply (no imported history in range — GetGoalCounts' own doc comment: an import span merges
// imported_events BY NAME, which the ClickHouse engine cannot see at all; the engine configured
// and reachable; this site allow-listed; any filter set compiles; the statement's own
// range/raw-only gate) PLUS chGoalsLimitEligible.
func chGoalsEligible(ctx context.Context, cfg DashboardEngineConfig, db *database.Client, site *database.Site, siteID string, start, end time.Time, pf database.PageFilters, limit int) bool {
	ok, _ := chGoalsGate(ctx, CHGoalsSurface, cfg, db, site, siteID, start, end, pf, limit)
	return ok
}

// chGoalsGate is chGoalsEligible with the request's imported-history merge (PUL-17,
// chread_imported.go): the goals card of the shared build merges a ready copy of the imported
// events.
func chGoalsGate(ctx context.Context, surface string, cfg DashboardEngineConfig, db *database.Client, site *database.Site, siteID string, start, end time.Time, pf database.PageFilters, limit int) (bool, importDecision) {
	if !chGoalsLimitEligible(limit) {
		return false, importDecision{}
	}
	if cfg.Mode == "" || cfg.Mode == "postgres" || cfg.Client == nil {
		return false, importDecision{}
	}
	// * PUL-16: ClickHouse being unavailable does NOT make a request ineligible (that silently
	// * served Postgres). An eligible request is routed to ClickHouse and, if it is down, fails
	// * with database.ErrClickHouseUnavailable (routeRead) — no Postgres fallback.
	if !siteEngineEligible(cfg, siteID) {
		return false, importDecision{}
	}
	if !pf.Empty() {
		if _, ok := compilePageFilter(pf); !ok {
			return false, importDecision{}
		}
	}
	scope, err := db.LoadImportScope(ctx, site)
	if err != nil {
		return false, importDecision{}
	}
	// PULSE-346: a range over the cap is admitted when per-day state may answer it.
	// PUL-17 (ruling Q5, Stage 1): a filtered one when the raw build's guards admit it (they run
	// in the build; a refusal is errFilteredOverBudget, the Postgres leaf through the router).
	if !chOverRangeDaystateEligible(start, end, pf, database.SiteLocation(site)) &&
		!chOverRangeFilteredEligible(start, end, pf, "day") &&
		!chDashboardRangeEligible(start, end) {
		return false, importDecision{}
	}
	d := decideImportedRead(ctx, mergingGate(surface), scope, start, end, pf)
	return d.ok, d
}

// chGoalsSurfaceCtx tags ctx with CHGoalsSurface when this exact request (including its own
// requested limit) is eligible — chListSurfaceCtx's identical shape (chread_lists.go), under
// goals' own eligibility check. An ineligible request's ctx is returned UNCHANGED:
// GetGoalStatsHandler then runs the Postgres leaf exactly as it always has. Also tags ctx with
// this request's own range end (analytics.WithRangeEnd, PULSE-291 part B) — chStatsSurfaceCtx's
// own identical addition.
func chGoalsSurfaceCtx(ctx context.Context, db *database.Client, site *database.Site, siteID string, start, end time.Time, pf database.PageFilters, limit int) context.Context {
	if ok, d := chGoalsGate(ctx, CHGoalsSurface, dashboardEngineConfig(), db, site, siteID, start, end, pf, limit); ok {
		return d.attach(analytics.WithRangeEnd(analytics.WithSurface(ctx, CHGoalsSurface), end))
	}
	return analytics.WithIneligible(ctx, CHGoalsSurface)
}

// chGoalsArm builds surface "goals"' ClickHouse arm: read the F4 shared build for (siteID, start,
// end, filters, live=false — a goal-stats request is never the live `?minutes=` view, the same
// reasoning chListArm's own doc comment gives for the 13 A6 routes). sb.GoalCounts() always
// carries up to chGoalsBuiltLimit rows regardless of the ORIGINAL request's own limit (this file's
// header comment) — fill each row's DisplayName from Postgres (ClickHouse holds no goals table,
// dashboard_engine.go's assembleCHDashboardResponse carries the identical note) via the SAME
// withGoalDisplayNames helper the dashboard response uses, then truncate to the request's own
// limit via chListTruncate (nil-in-nil-out, chread_lists.go's own doc comment — a genuinely empty
// goals card must read back exactly as GetGoalCounts' own nil, never a non-nil empty array).
func chGoalsArm(router *chread.Client, db *database.Client, site *database.Site, siteID string, start, end time.Time, pf database.PageFilters, limit int) func(context.Context) ([]*database.GoalCountStat, error) {
	filter := chListFilterOrNil(pf)
	return func(ctx context.Context) ([]*database.GoalCountStat, error) {
		cc := router.CHClient()
		if cc == nil {
			return nil, errCHReadRouterUnavailable
		}
		cfg := dashboardEngineConfig()
		timeout, watermarkBudget := chListArmTimeout()
		chCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()

		// The pod-wide CLICKHOUSE_LIVE_CONCURRENCY gate is acquired INSIDE sharedBuildOrDirect,
		// around the build closure only — a cache hit or a singleflight follower on this route's
		// own (site, range, filters) key never touches it (sharedBuildOrDirect's own doc comment).

		// Interval "" — the goals card reads no series of its own (chListArm's identical note).
		in := buildTodaySinglePassInputForCH(site, siteID, start, end, "", limit, site.HideUnknownLocations)
		snapshotAt := database.ReadSnapshotAt(chCtx)
		sb, err := sharedBuildOrDirect(chCtx, cfg, cc, siteID, in, snapshotAt, watermarkBudget, filter, pf, false, sharedBuildDaystateFirst)
		if err != nil {
			return nil, err
		}

		names, namesErr := db.GetGoalDisplayNames(ctx, siteID)
		if namesErr != nil {
			slog.Error("chread: goals arm failed to load goal display names", "error", namesErr, "siteID", siteID)
			return nil, namesErr
		}
		return chListTruncate(withGoalDisplayNames(sb.GoalCounts(), names), limit), nil
	}
}

// routedGoals runs a consumer's goal-counts read (the growth report's ranking) through the router
// under the consumer's surface when eligible — routedList's shape with goals' own eligibility and
// arm — else the leaf alone, counted as ineligible.
func routedGoals(ctx context.Context, db any, site *database.Site, start, end time.Time, filters []database.DimensionFilter, limit int,
	pgLeaf func(context.Context) ([]*database.GoalCountStat, error)) ([]*database.GoalCountStat, error) {
	return routedGoalsPage(ctx, db, site, start, end, database.PageFilters{Dimensions: filters}, limit, pgLeaf)
}

// routedGoalsPage is routedGoals for a consumer whose filters may carry event conditions (the member
// export's Goals and Events tables; routedListPage's rule): they reach the goals card's filtered pass,
// and a read ClickHouse cannot take is refused (errEventFilterOnPostgres), never answered with them
// left out.
func routedGoalsPage(ctx context.Context, db any, site *database.Site, start, end time.Time, pf database.PageFilters, limit int,
	pgLeaf func(context.Context) ([]*database.GoalCountStat, error)) ([]*database.GoalCountStat, error) {
	surface, ok := chConsumer(ctx)
	cdb, isClient := chConsumerDB(db)
	var eligible bool
	var d importDecision
	if ok && isClient {
		eligible, d = chGoalsGate(ctx, surface, dashboardEngineConfig(), cdb, site, site.ID, start, end, pf, limit)
	}
	if !eligible {
		if pf.HasEvents() {
			return nil, errEventFilterOnPostgres
		}
		return pgOnlyRead(chIneligibleConsumer(ctx, surface, ok), pgLeaf)
	}
	return routeReadForPage(d.attach(tagConsumer(ctx, surface, end)), pf, pgLeaf, chGoalsArm(chReadRouter(), cdb, site, site.ID, start, end, pf, limit))
}
