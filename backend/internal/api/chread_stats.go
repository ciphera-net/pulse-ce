package api

import (
	"context"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── PULSE-282 Track A4/A13 — previous-period stats (and its share twin) on the read router ─────
//
// Plan: an internal note §3 Track A (A4/A13 rows). A4's
// leaf (GetStatsForDateRange/GetFilteredStatsForDateRange, database/stats.go) is ALREADY proven
// equivalent to the dashboard statement's "headline" card by Track F1/F3's own demonstration suite
// (chread_equivalence_harness_test.go) — this file is the wiring that actually puts a real request
// through it, the same shape chread_lists.go (A6) already established for the 13 full-list routes:
// an eligibility gate plus one ClickHouse-arm closure, both going through the SAME F4 shared build
// (chdash.SharedBuildStore) a dashboard view's own current-period request may have already
// populated for the identical (site, range, filters) — though A4's own range (the PREVIOUS period)
// is, by definition, never the dashboard's own displayed range, so in practice this is almost
// always its own fresh build, cached for whichever OTHER reader of that same previous period asks
// next (a page reload, the share twin below).
//
// GetStatsHandler (stats.go) serves BOTH A4 (member GET /sites/:id/stats) and A13's stats half
// (share GET /public/sites/:id/stats) — one handler, two mounts, `resolvePublicScopedRange`
// deciding which start/end a given caller may ask for. Wiring it once here covers both routes; the
// public API's OWN /stats (C1), MCP get_stats (C4) and growth report headlines (C6) call
// PublicImportedStats/reports_payload.go directly, with no surface tag at all (Track G, second
// wave, plan §3) — their calls into GetStatsForDateRange/GetFilteredStatsForDateRange stay
// untouched, Postgres, byte for byte, exactly the plan's own "untagged callers stay Postgres"
// rule for this leaf.
//
// 🔑 Unlike chListsEligible (A6), this file does NOT reuse chDashboardRangeEligible's own RawOnly
// check: that check exists to keep a range Postgres would ALSO answer from a raw (non-rollup) scan
// from silently becoming exact on ClickHouse while the product question of "should it" is still
// open for the DASHBOARD's own current period. For A4 specifically, the plan states the opposite
// as the INTENDED outcome (§4.2 point 1): "Today these [surfaces, naming the previous-period KPI
// row by name] read rollup sketches... After the move they agree [with the dashboard's own exact
// current period]." So the only range gate this surface applies is the shared cost cap
// (chStatsRangeEligible, MaxRange) — the same DASHBOARD_CH_MAX_RANGE duration check every other
// Track A surface already shares — plus the row-count guard chdash.Client.checkRowGuard already
// applies inside GetDashboardCH/GetDashboardCHFiltered (reached through sharedBuildOrDirect below):
// a previous period wide enough to blow that cap (the busiest site's 30-day previous month, #960)
// refuses with chdash.ErrTooManyRows, routeRead classifies it "row_guard" (chreadErrorClass) and
// falls back to the UNCHANGED Postgres leaf, counted as a fallback — never surfaced to the caller
// as an error.
//
// 🔑 Interface shape, not *database.Client: GetStatsHandler is parametrised over StatsQueryStore
// (an interface — several existing tests inject a hand-written mock, never a real
// *database.Client: stats_test.go, imported_seam_test.go, dashboard_public_scoped_test.go,
// share_password_url_test.go), unlike GetTopPagesHandler and its A6 siblings, which already take a
// concrete *database.Client. chStatsEligible below therefore takes the already-loaded
// *database.ImportScope (GetStatsHandler already calls importScope(c, db, site) once, near the
// top, for the response's own provenance field — reused here rather than a second
// db.LoadImportScope call) instead of db itself, so a mock StatsQueryStore satisfies every real
// caller with zero interface-widening: a test's mock never configures DashboardEngineConfig either,
// so cfg.Mode/cfg.Client are at their zero value and chStatsEligible's very first check rejects it
// before anything resembling a real dependency is ever touched.

// CHStatsSurface is the CH_READ_<SURFACE> name this track registers — CH_READ_STATS.
const CHStatsSurface = "stats"

// chStatsRangeEligible is this surface's OWN range gate: the SAME shared cost cap every other
// Track A surface already enforces (dashboardCHGateConfigSnapshot's own MaxRange,
// DASHBOARD_CH_MAX_RANGE — dashboard_engine_range.go), deliberately WITHOUT
// chDashboardRangeEligible's RawOnly half — see this file's own header comment for why A4 does not
// share that second check. A zero/negative MaxRange (never configured) disables the cap entirely,
// identically to chDashboardRangeEligible's own convention.
func chStatsRangeEligible(start, end time.Time) bool {
	cfg := dashboardCHGateConfigSnapshot()
	if cfg.MaxRange > 0 && end.Sub(start) > cfg.MaxRange {
		return false
	}
	return true
}

// chStatsEligible applies the SAME baseline rules chDashboardEligible/chListsEligible already
// apply (the engine configured and reachable, this site allow-listed, any filter set compiles, no
// imported history in range) plus this surface's own range gate (chStatsRangeEligible) in place of
// chDashboardRangeEligible's RawOnly-inclusive one. scope is the caller's own already-loaded
// *database.ImportScope (this file's own header comment on why — never reloaded here); Span's own
// nil-receiver handling means a nil scope (should never happen from a real importScope call, but
// costs nothing to guard) reads as "no import span", the safe default.
func chStatsEligible(cfg DashboardEngineConfig, siteID string, start, end time.Time, pf database.PageFilters, scope *database.ImportScope, loc *time.Location) bool {
	ok, _ := chStatsGate(context.Background(), CHStatsSurface, cfg, siteID, start, end, pf, scope, loc)
	return ok
}

// chStatsGate is chStatsEligible with the request's imported-history merge (PUL-17,
// chread_imported.go): imported days in range no longer refuse the request outright; the headline
// merges a ready copy of them, decided last so a request the range gate refuses is not counted.
func chStatsGate(ctx context.Context, surface string, cfg DashboardEngineConfig, siteID string, start, end time.Time, pf database.PageFilters, scope *database.ImportScope, loc *time.Location) (bool, importDecision) {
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
	// PULSE-346: a range over the cap is admitted when per-day state may answer it (loc nil: no).
	// PUL-17 (ruling Q5, Stage 1): a filtered one when the raw build may (its guards run in the
	// build; a refusal is errFilteredOverBudget, the Postgres leaf through the router).
	if !chStatsRangeEligible(start, end) && !chOverRangeDaystateEligible(start, end, pf, loc) &&
		!chOverRangeFilteredEligible(start, end, pf, "day") {
		return false, importDecision{}
	}
	d := decideImportedRead(ctx, mergingGate(surface), scope, start, end, pf)
	return d.ok, d
}

// chStatsSurfaceCtx tags ctx with CHStatsSurface when this exact request is eligible
// (chStatsEligible) — an ineligible request's ctx is returned UNCHANGED, invisible to the router by
// construction (analytics.WithSurface's own doc comment), so GetStatsHandler's call into
// database.RouteRead below runs the Postgres leaf exactly as it always has. Also tags ctx with
// this request's own range end (analytics.WithRangeEnd, PULSE-291 part B) so a shadow comparison's
// ClassifyShadowDiff call can compare a CLOSED range strictly instead of always seeing a zero
// time.Time — only meaningful once the ctx is already surface-tagged, so it is set in the same
// branch.
func chStatsSurfaceCtx(ctx context.Context, siteID string, start, end time.Time, pf database.PageFilters, scope *database.ImportScope, loc *time.Location) context.Context {
	if ok, d := chStatsGate(ctx, CHStatsSurface, dashboardEngineConfig(), siteID, start, end, pf, scope, loc); ok {
		return d.attach(analytics.WithRangeEnd(analytics.WithSurface(ctx, CHStatsSurface), end))
	}
	return analytics.WithIneligible(ctx, CHStatsSurface)
}

// chStatsArmTimeout is chEventPropertiesArmTimeout's identical shape, reused by name — every
// router surface built in this package shares ONE configured timeout/watermark-budget pair, the
// dashboard engine's own (chread_lists.go's own doc comment on chListArmTimeout makes the same
// choice for A6).
func chStatsArmTimeout() (timeout, watermarkBudget time.Duration) {
	return chEventPropertiesArmTimeout()
}

// chStatsArm builds surface "stats"' ClickHouse arm: read the F4 shared build for (siteID, start,
// end, filters, live=false — A4/A13 are never the live `?minutes=` view, which stays Postgres by
// design, plan §0.3) and return its headline card (sb.Dash.Stats) — chListArm's own doc comment
// covers the identical shared-build seam (sharedBuildOrDirect) this reuses; the only difference is
// this surface reads ONE card (the headline, unbound by limit_n) rather than a limit_n-truncated
// list, so there is nothing to truncate here. limit 1 is passed to buildTodaySinglePassInputForCH
// purely as TodaySinglePassInput.Limit's own minimum-cost value for the (rare, test-only) path
// where cfg.SharedBuilds is nil and sharedBuildOrDirect therefore builds directly at that exact
// limit (sharedBuildOrDirect's own doc comment) — with a real SharedBuildStore configured (every
// production deployment since the F4 foundation lane), GetOrBuild escalates to
// chdash.SharedBuildListLimit regardless, exactly as every other Track A reader's own build does.
func chStatsArm(router *chread.Client, site *database.Site, siteID string, start, end time.Time, pf database.PageFilters) func(context.Context) (*database.Stats, error) {
	filter := chListFilterOrNil(pf)
	return func(ctx context.Context) (*database.Stats, error) {
		cc := router.CHClient()
		if cc == nil {
			return nil, errCHReadRouterUnavailable
		}
		cfg := dashboardEngineConfig()
		timeout, watermarkBudget := chStatsArmTimeout()
		chCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()

		// The pod-wide CLICKHOUSE_LIVE_CONCURRENCY gate is acquired INSIDE sharedBuildOrDirect,
		// around the build closure only — a cache hit or a singleflight follower on this route's
		// own (site, range, filters) key never touches it (sharedBuildOrDirect's own doc comment).

		// Interval "" — this surface reads no series at all (chListArm's own identical choice and
		// doc comment: today_single_pass.go's DailyStats population stays gated on "hour"/"day"
		// and simply never fires for "").
		in := buildTodaySinglePassInputForCH(site, siteID, start, end, "", 1, site.HideUnknownLocations)
		// PULSE-338: the headline alone from a cached build or per-day state, before any full
		// build (chread_card_daystate.go).
		if stats, ok := narrowCardRead(chCtx, cfg, cc, "stats", siteID, in, "day", pf,
			func(sb *chdash.SharedBuild) *database.Stats { return sb.Dash.Stats },
			func(ctx context.Context, nin database.TodaySinglePassInput, openDayMode string) (*database.Stats, error) {
				return statsDaystate(ctx, cc, nin, openDayMode)
			}); ok {
			return stats, nil
		}
		snapshotAt := database.ReadSnapshotAt(chCtx)
		sb, err := sharedBuildOrDirect(chCtx, cfg, cc, siteID, in, snapshotAt, watermarkBudget, filter, pf, false, sharedBuildDaystateFirst)
		if err != nil {
			return nil, err
		}
		return sb.Dash.Stats, nil
	}
}
