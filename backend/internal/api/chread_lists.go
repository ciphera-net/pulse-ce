package api

import (
	"context"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── PULSE-282 Track A6 — the 13 full-list dimension routes on the ClickHouse read router ───────
//
// Plan: an internal note §3 Track A (A6 row, §1.4's A6
// table entry). Every one of /pages, /entry-pages, /exit-pages, /referrers, /countries, /cities,
// /regions, /languages (+ ?group=language), /timezones, /browsers, /os, /devices,
// /screen-resolutions is already "a card of the statement" — the SAME four-stage ClickHouse
// dashboard build (today_single_pass_ch_sql.go) the dashboard page itself runs, just read at a
// different (usually larger) `limit`. chListArm below is the ONE ClickHouse-arm shape every one of
// those 13 handlers wires in via database.RouteRead (chread_dispatch.go's own generic export) —
// never a dedicated `...Routed` method per route, since the shape (`func(ctx) ([]T, error)`
// wrapping the row-type its own Postgres leaf already returns) is identical across all 13.
//
// F4 is what makes this cheap: chListArm reads from (or builds into) the SAME
// chdash.SharedBuildStore the dashboard build path writes to (dashboard_engine.go's
// sharedBuildOrDirect) — a full-list request that lands after the dashboard's own build for the
// identical (site, range, filters) costs a cache lookup, not a second ClickHouse statement.

// CHListsSurface is the CH_READ_<SURFACE> name this track registers — CH_READ_LISTS.
const CHListsSurface = "lists"

// chListLimitEligible is this surface's OWN limit cap, shared with campaigns (chread_campaigns.go).
//
// 🔁 PUL-17 (Phase 2 of the two-engine split): the cap is LimitMaxPages (1,000) — the most any
// list route's own ParseLimit accepts — where it used to be chdash.SharedBuildListLimit (250).
// The 250 line (PULSE-291 part C) was a cost choice made while Postgres could serve the larger
// lists; with no Postgres analytics reads by ruling (09-10-2026) the choice is ClickHouse at the
// requested size or Postgres, and a list over 250 rows went to Postgres uncounted. The statement
// ranks every card on cheap row counts and computes exact visitors only for the candidate set
// (today_single_pass_ch_sql.go's pg_cheap/pg_cand), so a larger limit widens the candidate set and
// the output, not the scan. chdash.SharedBuildStore.GetOrBuild builds at max(minLimit,
// SharedBuildListLimit) and never serves fewer rows than minLimit, so a 300-row request is one build
// at 300, cached for its (site, range, filters, live) key like any other.
func chListLimitEligible(limit int) bool {
	return limit <= LimitMaxPages
}

// chListLimitEligibleFor is chListLimitEligible with the member export's own ceiling (R63 of 16-11-2026). The export
// (site_export.go) asks every table for one row more than the reader's choice, so it can tell a complete table from a
// cut one: 1,001 rows for "1,000" and exportRowCap+1 for "All rows". Both were past the 1,000 cap, so the read went to
// the Postgres leaf, which the ingest cut refuses, and only "100" worked. The export is the one consumer whose lists
// may run that large; it reads them from the same shared build at the size it asks for (both engines take any limit:
// the raw statement widens its candidate set, the day-state merge its dim_limit), and every other surface keeps the
// 1,000 cap. chdash.SharedBuildStore keeps a build of more than SharedBuildRetainLimit rows only briefly
// (sharedBuildOversizeTTL), so an export's big lists do not stay in a pod's memory.
func chListLimitEligibleFor(surface string, limit int) bool {
	if surface == CHExportSurface {
		return limit <= exportRowCap+1
	}
	return chListLimitEligible(limit)
}

// chListsEligible applies the SAME baseline rules chDashboardEligible/chEventPropertiesEligible
// already apply (no imported history in range, the engine configured and reachable, this site
// allow-listed, any filter set compiles) PLUS chDashboardRangeEligible's own range/raw-only gate
// (dashboard_engine_range.go) and chListLimitEligible — A6 reuses the IDENTICAL statement the
// dashboard build does, so it is eligible for exactly the ranges (and, since PULSE-291, the
// limit) that statement is, never more.
//
// Loads its OWN database.ImportScope (db.LoadImportScope) rather than taking the caller's
// already-loaded one: GetTimezonesHandler (the one A6 route with no importScope/cardImported call
// at all — timezones carry no import-provenance card) has no scope value to pass, and
// chEventPropertiesEligible's own doc comment already establishes this exact precedent ("Treats a
// failed LoadImportScope as ineligible... lets the Postgres leaf's own identical LoadImportScope
// call, if any, surface that failure the normal way") — the extra round trip costs one indexed
// Postgres read per list request, same as that surface already pays.
func chListsEligible(ctx context.Context, cfg DashboardEngineConfig, db *database.Client, site *database.Site, siteID string, start, end time.Time, pf database.PageFilters, limit int) bool {
	ok, _ := chListsGate(ctx, CHListsSurface, cfg, db, site, siteID, start, end, pf, limit)
	return ok
}

// chListsGate is chListsEligible with the request's imported-history merge (PUL-17,
// chread_imported.go): every list reads a card of the shared build, which merges a ready copy of
// the imported days in range; decided last, after the range gate.
func chListsGate(ctx context.Context, surface string, cfg DashboardEngineConfig, db *database.Client, site *database.Site, siteID string, start, end time.Time, pf database.PageFilters, limit int) (bool, importDecision) {
	if !chListLimitEligibleFor(surface, limit) {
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

// chListFilterOrNil compiles filters into the ClickHouse arm's own CompiledDashboardFilter, or nil
// for an empty filter set — nil, never an error, on a compile failure: chListsEligible's own
// identical check already keeps the ctx untagged (so routeRead never calls the arm at all) when
// compilation fails, the same "re-compile at the call site rather than thread the result through"
// shape buildDashboardOnce's own chIn/chFilter construction already uses (dashboard_engine.go's
// NON-NEGOTIABLE-shaped comment there).
func chListFilterOrNil(pf database.PageFilters) *CompiledDashboardFilter {
	// A dimension filter that does not compile gives nil, as before. With event conditions in pf that
	// nil cannot reach a build: sharedBuildOrDirect refuses conditions arriving without their compiled
	// filter (database.ErrEventConditionsNeedFilteredBuild) rather than build for every visitor.
	compiled, _ := compilePageFilter(pf)
	return compiled
}

// chListArmTimeout is chEventPropertiesArmTimeout's identical shape, reused by name rather than
// imported (that function lives in chread_event_properties.go, same package, so this really is a
// call, not a duplicate) — every router surface built in this package shares ONE configured
// timeout/watermark-budget pair, the dashboard engine's own.
func chListArmTimeout() (timeout, watermarkBudget time.Duration) {
	return chEventPropertiesArmTimeout()
}

// chListArm builds surface "lists"' ClickHouse arm for ONE dimension card: read the F4 shared
// build for (siteID, start, end, filters, isLive) when it already covers limit, else run the
// dashboard statement at max(limit, chdash.SharedBuildListLimit) through it —
// chdash.SharedBuildStore.GetOrBuild's own doc comment covers both cases, and sharedBuildOrDirect
// (dashboard_engine.go) is the SAME seam the dashboard build path itself goes through, reused here
// rather than duplicated. extract pulls this route's own card out of the resulting
// *database.TodayDashboard; the returned slice is truncated to limit — never more, even when the
// shared build itself carries up to 250 rows for some OTHER reader's sake.
//
// 🔴 isLive MUST mirror the caller's own request (whether it carries ?minutes=), NEVER a bare
// `false` — a full-list route IS the live view exactly as often as the dashboard route is
// (liveWindowBounds/dashboardRange apply ?minutes= identically to both; PULSE-341's own doc
// comment already says so: "the live view's dashboard AND ITS LIST CARDS"). This file used to pass
// a hardcoded `false` here on the reasoning that "a full-list route is never the live view" —
// contradicted by production traffic (the largest site's live view polling /pages, /referrers,
// /countries, /browsers with ?minutes=5, measured 08-10-2026) and by chdash.SharedBuildKey's own
// Live field, whose ENTIRE purpose is to separate a live poll's cache bucket from a plain read of
// the identical [start,end) — never to separate one live CARD from another. Because every other
// Track A arm (chStatsArm/chSeriesArm/chGoalsArm, and this one before the fix) passed `false`
// unconditionally while the dashboard route itself passes the request's real isLive
// (buildDashboardViaClickHouse, stats.go's `in.live`), a live poll's dashboard card landed on key
// {..., Live: true} while every list card for the SAME [start,end) landed on {..., Live: false} —
// two cache buckets for one window, so PULSE-341's own 5-second floor (which does make every
// card's start/end agree) could never let them join the SAME GetOrBuild entry. Measured in
// production system.query_log (08-10-2026, user pulse_dashboard, log_comment pul15-live-*): the
// full 4-temp-table + final-SELECT build (ch_marks/ch_marks_narrow/ch_visits/ch_nu/ch_dim_out +
// the all-cards SELECT) ran roughly every 5 seconds on TWO separate keys per poll — once for the
// dashboard's own Live=true build, once (shared across pages/referrers/countries/browsers) for
// their common Live=false build — doubling ClickHouse work for no data difference: the key's own
// doc comment already states "data is identical either way (both read the exact same
// [Start, End))". Passing the real isLive here lets a live poll's list cards join the dashboard's
// own build (or vice versa, whichever request lands first) instead of forcing a second, redundant
// one. For a NON-live request (period=today/7d/30d/etc, the overwhelmingly common case for this
// surface) isLive is false exactly as before, so the daystate-first attempt below is unaffected.
func chListArm[T any](router *chread.Client, site *database.Site, siteID string, start, end time.Time, pf database.PageFilters, limit int, isLive bool, extract func(*database.TodayDashboard) []T) func(context.Context) ([]T, error) {
	filter := chListFilterOrNil(pf)
	return func(ctx context.Context) ([]T, error) {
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
		// own (site, range, filters, isLive) key never touches it (sharedBuildOrDirect's own doc
		// comment).

		// Interval "" — this card reads no series at all, so there is nothing for
		// TodaySinglePassInput.Interval to select (today_single_pass.go's own DailyStats
		// population stays gated on "hour"/"day" and simply never fires for "").
		in := buildTodaySinglePassInputForCH(site, siteID, start, end, "", limit, site.HideUnknownLocations)
		snapshotAt := database.ReadSnapshotAt(chCtx)
		// isLive here is ONLY (a) the chdash.SharedBuildKey component that lets this card join the
		// dashboard route's own build for the identical live window (see the doc comment above),
		// and (b) sharedBuildOrDirect's `!live` guard on attempting the daystate-first read. Neither
		// changes this card's ANSWER: daystateCardRangeShapeOK already refuses any range that is not
		// whole site-local days regardless of isLive (a 5-minute live window never qualifies), so a
		// genuinely live isLive=true request skips that attempt exactly as it already failed it
		// before — it never reaches a different branch than today's behaviour did.
		sb, err := sharedBuildOrDirect(chCtx, cfg, cc, siteID, in, snapshotAt, watermarkBudget, filter, pf, isLive, sharedBuildDaystateFirst)
		if err != nil {
			return nil, err
		}
		return chListTruncate(extract(sb.Dash), limit), nil
	}
}

// chListTruncate is chdash's own unexported truncate(), duplicated at this one call site rather
// than exported from that package: a cache-internal detail (chdash.SharedBuild's own accessor
// methods already apply it for every card chdash itself exposes a typed getter for) that this
// file's extract-then-truncate shape needs once more, generically, for whichever row type a given
// route's own leaf returns. Same contract, INCLUDING chdash.truncate's own nil-in-nil-out fix
// (PULSE-282 Track A7/A10): never panics on limit <= 0 or limit >= len(rows), never returns rows
// itself (always a fresh slice), and a nil rows (the dashboard build genuinely carried zero rows
// for this card) truncates to nil, never a non-nil empty slice — every Postgres leaf this router
// falls back to returns nil on zero rows (`var out []*T`, never assigned), so this is the one
// input shape where "make a fresh slice of the right length" used to silently diverge from it.
func chListTruncate[T any](rows []T, limit int) []T {
	if rows == nil {
		return nil
	}
	if limit < 0 {
		limit = 0
	}
	if limit >= len(rows) {
		out := make([]T, len(rows))
		copy(out, rows)
		return out
	}
	out := make([]T, limit)
	copy(out, rows[:limit])
	return out
}

// chListSurfaceCtx tags ctx with CHListsSurface when this exact request (including its own
// requested limit, PULSE-291 part C) is eligible (chListsEligible) — an ineligible request's ctx
// is returned UNCHANGED, which is invisible to the router by construction (analytics.WithSurface's
// own doc comment): it runs the Postgres leaf below exactly as it always has, with no router
// involvement at all. Every one of the 13 handlers calls this once, right after its own
// importScope/dashboardRange/ParseFilters calls, in place of hand-writing the eligibility-then-tag
// pair chEventPropertiesEligible/WithSurface's own call sites already show. Also tags ctx with
// this request's own range end (analytics.WithRangeEnd) — chStatsSurfaceCtx's own identical
// addition.
func chListSurfaceCtx(ctx context.Context, db *database.Client, site *database.Site, siteID string, start, end time.Time, pf database.PageFilters, limit int) context.Context {
	if ok, d := chListsGate(ctx, CHListsSurface, dashboardEngineConfig(), db, site, siteID, start, end, pf, limit); ok {
		return d.attach(analytics.WithRangeEnd(analytics.WithSurface(ctx, CHListsSurface), end))
	}
	return analytics.WithIneligible(ctx, CHListsSurface)
}
