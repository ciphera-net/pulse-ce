package database_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chfilter"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ══════════════════════════════════════════════════════════════════════════
// PULSE-236 — ClickHouse dashboard engine: the hard cases the exactness
// contract names explicitly (same-microsecond ties, DST days, excluded/
// convicted rows, multi-day ranges).
// ══════════════════════════════════════════════════════════════════════════
//
// These seed an EXPLICIT historical range (never "today" — rrTodayTS anchors to the real
// current day, which cannot be made to land on a chosen DST transition), so they build the
// ClickHouse input directly rather than through chBuild/tspInput.

// chBuildExplicit runs the ClickHouse engine over an arbitrary [start, end] range — exercising
// the "ANY range" generalisation (today_single_pass_ch_sql.go), not just a period=today window.
func chBuildExplicit(t *testing.T, cc *chdash.Client, siteID string, start, end time.Time, interval string, limit int, hideUnknown bool) *database.TodayDashboard {
	t.Helper()
	seriesEnd := end
	if now := time.Now(); now.Before(seriesEnd) {
		seriesEnd = now
	}
	in := database.TodaySinglePassInput{
		SiteID: siteID, StartDate: start, EndDate: end, Timezone: rrTZ, Loc: rrLoc,
		SeriesEnd: seriesEnd, Interval: interval, Limit: limit,
		CountryLimit: 250, GoalsLimit: 100, HideUnknownLocations: hideUnknown,
	}
	dash, err := cc.GetDashboardCH(context.Background(), in, time.Now(), time.Second)
	if err != nil {
		t.Fatalf("GetDashboardCH: %v", err)
	}
	return dash
}

// chBuildExplicitFiltered is chBuildExplicit's filtered twin — GetDashboardCHFiltered over an
// arbitrary [start, end] range, filters compiled through the real chfilter.Compile the production
// dashboard engine itself uses (internal/api/dashboard_engine.go's compileDashboardFilter).
func chBuildExplicitFiltered(t *testing.T, cc *chdash.Client, siteID string, start, end time.Time, interval string, limit int, hideUnknown bool, filters []database.DimensionFilter) *database.TodayDashboard {
	t.Helper()
	where, args, sessionScope, err := chfilter.Compile(filters, rrTZ)
	if err != nil {
		t.Fatalf("chfilter.Compile: %v", err)
	}
	seriesEnd := end
	if now := time.Now(); now.Before(seriesEnd) {
		seriesEnd = now
	}
	in := database.TodaySinglePassInput{
		SiteID: siteID, StartDate: start, EndDate: end, Timezone: rrTZ, Loc: rrLoc,
		SeriesEnd: seriesEnd, Interval: interval, Limit: limit,
		CountryLimit: 250, GoalsLimit: 100, HideUnknownLocations: hideUnknown,
	}
	dash, err := cc.GetDashboardCHFiltered(context.Background(), in, time.Now(), time.Second, where, args, sessionScope)
	if err != nil {
		t.Fatalf("GetDashboardCHFiltered: %v", err)
	}
	return dash
}

func mustMarkExcluded(t *testing.T, c *database.Client, id string) {
	t.Helper()
	if _, err := c.DB().Exec(`UPDATE events SET excluded = true WHERE id = $1`, id); err != nil {
		t.Fatalf("mark excluded: %v", err)
	}
}

// mustMarkExcludedNull sets eventID's `excluded` column to NULL directly — the shape PULSE-236's
// own second-round divergence needs. `events.excluded` is `BOOLEAN DEFAULT false` with NO `NOT
// NULL` constraint (migrations/085_add_page_rules.sql), and rrSeedEvent always inserts an
// explicit `false`, so reaching this state needs the same direct UPDATE mustMarkExcluded uses for
// `true`.
func mustMarkExcludedNull(t *testing.T, c *database.Client, id string) {
	t.Helper()
	if _, err := c.DB().Exec(`UPDATE events SET excluded = NULL WHERE id = $1`, id); err != nil {
		t.Fatalf("mark excluded null: %v", err)
	}
}

// mustMarkConvicted sets eventID's cerberus_verdict_id to a REAL cerberus_verdicts row —
// events.cerberus_verdict_id's foreign key points there (NOT at cerberus_decisions, a separate
// audit-trail table with no FK from events at all — confirmed from \d events' own constraint
// list), so a made-up UUID 23503s.
func mustMarkConvicted(t *testing.T, c *database.Client, siteID, sessionID, eventID string) {
	t.Helper()
	verdictID := uuid.New().String()
	now := time.Now()
	if _, err := c.DB().Exec(`INSERT INTO cerberus_verdicts
		(id, subject_kind, subject_key, scope_site_id, state, strength, evidence_from, evidence_to, enforce_from, expires_at)
		VALUES ($1, 'session', $2, $3, 'active', 'strong', $4, $4, $4, $5)`,
		verdictID, sessionID, siteID, now, now.Add(24*time.Hour)); err != nil {
		t.Fatalf("seed cerberus_verdicts: %v", err)
	}
	if _, err := c.DB().Exec(`UPDATE events SET cerberus_verdict_id = $1 WHERE id = $2`, verdictID, eventID); err != nil {
		t.Fatalf("mark convicted: %v", err)
	}
}

// bruDate is site-local midnight for a historical (y, m, d) in Europe/Brussels — never time.Now().
func bruDate(y int, m time.Month, d int) time.Time {
	return time.Date(y, m, d, 0, 0, 0, 0, rrLoc)
}

// TestCHDashboardDSTAndMultiDayRange seeds a week spanning Brussels' 2025 fall-back DST transition
// (26-10-2025, 03:00 CEST -> 02:00 CET) and compares the ClickHouse engine's hourly AND daily
// series, headline and dimension cards against the real per-card Postgres methods for the exact
// same multi-day window — the Postgres single pass (today_single_pass_sql.go) never attempted a
// range wider than one day, so there is no Postgres single-pass oracle to lean on here; the only
// oracle that matters is the real per-card build, same as every other test in this file.
//
// 🔴 PUL-17: this test used the 2026 transition (24-31 Oct 2026) while that week was in the
// FUTURE, so the series grid ended at "now", before the window, and both engines returned an
// empty series — it compared nothing, and would have started failing once the 2026 fall-back hour
// passed. It now uses a past week. The hour series differs on the repeated hour by design (real
// hours on ClickHouse, wall-clock hours on Postgres — chdash_hour_series_dst_test.go), so the
// hour grain is compared on every other hour; the day grain and every card are compared in full.
func TestCHDashboardDSTAndMultiDayRange(t *testing.T) {
	c, siteID := rrSetupIn(t, rrDefaultTZ)
	cc := chClient(t)
	ctx := context.Background()

	start := bruDate(2025, time.October, 24)
	end := bruDate(2025, time.October, 31).Add(-time.Microsecond) // [24th, 31st) inclusive of the 30th
	ensureVisitorEquivPartition(t, c, start)

	// One visit entirely BEFORE the fall-back (24th), one visit straddling the fall-back night
	// itself (started 26th 02:30 CEST, continues past the repeated 02:xx hour into 03:30 CET —
	// a real gap of 2h, so two visits), one visit on the 28th (an ordinary post-DST day).
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "dst-pre", visitorID: "dst-pre-v", path: "/a", country: "BE",
		ts: time.Date(2025, time.October, 24, 10, 0, 0, 0, rrLoc), engagedDuration: rrF64(12)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "dst-cross", visitorID: "dst-cross-v", path: "/b", country: "FR",
		ts: time.Date(2025, time.October, 26, 0, 30, 0, 0, time.UTC), engagedDuration: rrF64(9)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "dst-cross", visitorID: "dst-cross-v", path: "/c", country: "FR",
		ts: time.Date(2025, time.October, 26, 2, 30, 0, 0, time.UTC), engagedDuration: rrF64(14)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "dst-post", visitorID: "dst-post-v", path: "/d", country: "DE",
		ts: time.Date(2025, time.October, 28, 15, 0, 0, 0, rrLoc), engagedDuration: rrF64(20)})

	ch := chRawConn(t)
	chLoadSiteFixture(t, c, ch, siteID)

	day := chBuildExplicit(t, cc, siteID, start, end, "day", 10, false)
	if len(day.DailyStats) != 7 {
		t.Fatalf("day series has %d buckets, want 7 — the window must be in the past", len(day.DailyStats))
	}
	p224vCompareEverything(t, ctx, c, siteID, start, end, rrTZ, "day", 10, 250, 100, false, day)

	hour := chBuildExplicit(t, cc, siteID, start, end, "hour", 10, false)
	seriesRealSteps(t, hour.DailyStats, start, time.Hour, 7*24+1)
	pg, err := c.GetTimeSeriesStats(ctx, siteID, start, end, "hour", nil, rrTZ)
	if err != nil {
		t.Fatalf("GetTimeSeriesStats: %v", err)
	}
	seriesAgreeOutsideWallLabels(t, hour.DailyStats, pg, start, time.Hour, func(l time.Time) bool {
		return l.Day() == 26 && l.Hour() == 2
	})
}

// TestCHDashboardSameMicrosecondTieBreak seeds two pageviews in the SAME session at the IDENTICAL
// microsecond timestamp (D3's own scenario: "only a session with two events sharing the exact
// same timestamp can ever observe the difference"). Both engines must still agree on every
// headline/visit-level number — vid numbering, entry/exit path and duration cannot depend on
// which of the two ties the executor happened to visit first, because `id` is each statement's
// own explicit, unconditional final tie-break (today_single_pass_ch_sql.go's `ev`/`marks`
// windows order by `timestamp, id`, matching the Postgres statement's own D3 ruling).
func TestCHDashboardSameMicrosecondTieBreak(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()

	start := bruDate(2026, time.October, 12)
	end := bruDate(2026, time.October, 13).Add(-time.Microsecond)
	tie := time.Date(2026, time.October, 12, 14, 0, 0, 123456000, rrLoc)

	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "tie-s", visitorID: "tie-v", path: "/tie-a", country: "BE",
		ts: tie, engagedDuration: rrF64(5)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "tie-s", visitorID: "tie-v", path: "/tie-b", country: "BE",
		ts: tie, engagedDuration: rrF64(7)})

	ch := chRawConn(t)
	chLoadSiteFixture(t, c, ch, siteID)

	dash := chBuildExplicit(t, cc, siteID, start, end, "hour", 10, false)
	p224vCompareEverything(t, ctx, c, siteID, start, end, rrTZ, "hour", 10, 250, 100, false, dash)
}

// TestCHDashboardExcludedAndConvictedRowsNeverCount seeds three pageviews in one visit, then
// marks one excluded (Cerberus's own `excluded` flag) and one convicted (`cerberus_verdict_id`
// set) DIRECTLY in Postgres — both engines' own base filters
// (`excluded = false AND cerberus_verdict_id IS NULL` / `excluded = 0 AND cerberus_verdict_id IS
// NULL`) must drop them identically, leaving only the one clean pageview counted everywhere.
func TestCHDashboardExcludedAndConvictedRowsNeverCount(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()

	start := bruDate(2026, time.October, 15)
	end := bruDate(2026, time.October, 16).Add(-time.Microsecond)

	keepID := rrSeedEvent(t, c, siteID, rrEvent{sessionID: "ec-s", visitorID: "ec-v", path: "/keep", country: "BE",
		ts: time.Date(2026, time.October, 15, 9, 0, 0, 0, rrLoc), engagedDuration: rrF64(11)})
	excludedID := rrSeedEvent(t, c, siteID, rrEvent{sessionID: "ec-s", visitorID: "ec-v", path: "/excluded", country: "BE",
		ts: time.Date(2026, time.October, 15, 9, 1, 0, 0, rrLoc), engagedDuration: rrF64(99)})
	convictedID := rrSeedEvent(t, c, siteID, rrEvent{sessionID: "ec-s2", visitorID: "ec-v2", path: "/convicted", country: "BE",
		ts: time.Date(2026, time.October, 15, 10, 0, 0, 0, rrLoc), engagedDuration: rrF64(77)})
	_ = keepID
	mustMarkExcluded(t, c, excludedID)
	mustMarkConvicted(t, c, siteID, "ec-s2", convictedID)

	ch := chRawConn(t)
	chLoadSiteFixture(t, c, ch, siteID)

	dash := chBuildExplicit(t, cc, siteID, start, end, "hour", 10, false)
	p224vCompareEverything(t, ctx, c, siteID, start, end, rrTZ, "hour", 10, 250, 100, false, dash)

	// Belt and suspenders beyond the oracle comparison: assert the EXACT expected shape directly,
	// so a bug that happened to affect BOTH engines identically (and so would pass the oracle
	// comparison above while still being wrong) cannot hide.
	if dash.Stats.Pageviews != 1 || dash.Stats.Visitors != 1 {
		t.Errorf("excluded/convicted rows leaked into counts: got pageviews=%d visitors=%d, want 1/1",
			dash.Stats.Pageviews, dash.Stats.Visitors)
	}
	for _, p := range dash.TopPages {
		if p.Path != "/keep" {
			t.Errorf("excluded/convicted path %q reached the pages card", p.Path)
		}
	}
}

// TestCHDashboardNullExcludedRowDroppedLikePostgres is the regression for the PULSE-236
// second-round auditor finding: today_single_pass_ch_sql.go's `ev`/`eq_base` row-level filter
// used `NOT coalesce(excluded, false)`, which KEEPS a row whose `excluded` is NULL (coalesce
// substitutes false, NOT false = true = keep). Postgres's own spelling — `excluded = false`, used
// by every other read path in this codebase (dimension_rates.go, stats.go, visitors.go,
// rollup_*.go, aggregator/*.go, journeys/aggregator.go — ~50 occurrences, none coalesced) —
// instead evaluates to NULL for a NULL row, and a WHERE clause treats NULL as failing the filter:
// Postgres DROPS it. ClickHouse's WHERE has the identical three-valued-logic behaviour for
// `excluded = false` (proven directly against 25.8.33.6 with a 3-row Nullable(Bool) fixture of
// false/true/NULL: it keeps only the false row), so the correct translation needs no coalesce()
// at all — removing it both fixes the divergence and is the simpler expression.
//
// `events.excluded` is `BOOLEAN DEFAULT false` with NO `NOT NULL` constraint
// (migrations/085_add_page_rules.sql), so the state is schema-legal even though the one known
// writer that could leave a NULL behind (quarantine.go's restore path) was already patched by
// migration 122's own COALESCE-on-restore — the sibling `quarantined_events.excluded` column
// held NULL on 99.8% of its rows before a backfill closed it (migration 122's own measurement),
// so this is not a hypothetical shape for this codebase. The CDC pipeline passes a Postgres NULL
// through as a literal ClickHouse NULL for every Nullable-registered column, `excluded` included
// (internal/cdc/decode.go's `case 'n'`, internal/cdc/columns.go:71) — it does not coalesce at the
// replication layer, so whatever NULL state Postgres has is mirrored faithfully into ClickHouse
// and this SQL-level bug is live the moment one exists.
func TestCHDashboardNullExcludedRowDroppedLikePostgres(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()

	start := bruDate(2026, time.October, 19)
	end := bruDate(2026, time.October, 20).Add(-time.Microsecond)

	keepID := rrSeedEvent(t, c, siteID, rrEvent{sessionID: "ne-keep-s", visitorID: "ne-keep-v", path: "/keep", country: "BE",
		ts: time.Date(2026, time.October, 19, 9, 0, 0, 0, rrLoc), engagedDuration: rrF64(15)})
	nullID := rrSeedEvent(t, c, siteID, rrEvent{sessionID: "ne-null-s", visitorID: "ne-null-v", path: "/null-excluded", country: "BE",
		ts: time.Date(2026, time.October, 19, 10, 0, 0, 0, rrLoc), engagedDuration: rrF64(42)})
	_ = keepID
	mustMarkExcludedNull(t, c, nullID)

	ch := chRawConn(t)
	chLoadSiteFixture(t, c, ch, siteID)

	dash := chBuildExplicit(t, cc, siteID, start, end, "hour", 10, false)
	p224vCompareEverything(t, ctx, c, siteID, start, end, rrTZ, "hour", 10, 250, 100, false, dash)

	// Belt and suspenders beyond the oracle comparison, same discipline as
	// TestCHDashboardExcludedAndConvictedRowsNeverCount: name the exact expected shape so a bug
	// that happened to affect both engines identically cannot hide behind the comparison above.
	// Before the fix, ClickHouse's `NOT coalesce(excluded, false)` kept the NULL-excluded row —
	// this would have reported pageviews=2 visitors=2 and leaked /null-excluded into TopPages.
	if dash.Stats.Pageviews != 1 || dash.Stats.Visitors != 1 {
		t.Errorf("NULL-excluded row leaked into counts: got pageviews=%d visitors=%d, want 1/1",
			dash.Stats.Pageviews, dash.Stats.Visitors)
	}
	for _, p := range dash.TopPages {
		if p.Path != "/keep" {
			t.Errorf("NULL-excluded path %q reached the pages card", p.Path)
		}
	}
}

// TestCHDashboardLegacyDurationNullVisibleDurationEquivalence is the regression for the
// production ClickHouse≠Postgres divergence a 204-day range check found on its earliest days.
//
// Root cause (confirmed on data, not assumed): chLegacyPageTimeExpr()'s old text was
// `least(duration, visible_duration, 1800)`. Postgres's LEAST() IGNORES a NULL argument
// (LEAST(duration, NULL, 1800) = LEAST(duration, 1800)); ClickHouse's least() PROPAGATES one —
// any NULL argument makes the whole call NULL. Production carries 2,188 rows with `duration`
// NOT NULL and `visible_duration` NULL (a tracker older than v1.2.0, newest 2026-04-28, before
// visible_duration existed at all), so every one of them silently went from a measured number on
// Postgres to "no signal" on ClickHouse alone — and no fixture in this suite had ever carried
// that exact (duration set, visible_duration NULL) combination, so the suite stayed green while
// production was already wrong.
//
// Fixture shapes, deliberately mixed (the production rows never arrive alone):
//   - "legacy-bounce": ONE pageview, duration set, visible_duration AND engaged_duration both
//     NULL — the single page is both first and last, so PageTimeExpr takes the ELSE arm
//     (RowDwellExpr directly, no gap to fall back on). This is the exact shape the old
//     expression turned into a silent NULL: a real, measured visit reporting as unmeasured.
//   - "legacy-both": ONE pageview, duration AND visible_duration BOTH set (the ordinary case
//     LEAST was always correct for) — proves the fix's coalesce() is a no-op here and does not
//     regress the case that never needed it.
//   - "legacy-gap": TWO pageviews in one visit. The FIRST carries duration set / visible_duration
//     NULL and is NOT the last page, so it exercises PageTimeExpr's OTHER arm
//     (least(coalesce(RowDwell, gap), gap)): the old expression did not turn this page's time
//     into NULL (gap backfills it), it silently turned it into the WRONG non-null number — the
//     unbounded inter-page gap instead of the bounded legacy estimate. The SECOND page is an
//     ordinary v1.2.0+ engaged-duration beacon and is the visit's last page.
//   - "legacy-nodata": ONE pageview with duration, visible_duration AND engaged_duration all
//     NULL — a true never-measured page. Both engines must still agree it is unmeasured; the fix
//     must not manufacture a signal that was never there.
//
// Two ranges prove the fix generalises, not just the single scenario it was found in: a
// SINGLE-DAY query covering only legacy-bounce/legacy-both, then a MULTI-DAY query spanning both
// seeded days (adding legacy-gap/legacy-nodata) — every card compared against the real per-card
// Postgres oracle both times, for both "hour" and "day" series intervals.
//
// 🔑 Dates are FUTURE-dated, not merely historical-but-arbitrary, and the year is computed from the clock: the
// fixture was written for 7 and 8 December 2026, and on 07-12-2026 that day began in the site zones rrSetup picks
// (Pacific/Tongatapu first), the series grid stopped being empty, and the test failed on unchanged code (the
// same trap TestCHDashboardDSTAndMultiDayRange's header records for its own 2026 week): GetTimeSeriesStats' per-DAY oracle reads past days from
// `daily_stats`/`dashboard_daily` (stats.go's `past_stats` CTE), never live `events` — a seeded
// fixture with no aggregator run produces an oracle series of ZEROS for any day strictly before
// real `NOW()`, which would disagree with the ClickHouse engine's always-live series for a
// reason that has nothing to do with this fix. A future date clamps BOTH engines' series grid to
// `LEAST(end, NOW())` identically (today_single_pass_ch_sql.go's own doc comment on why the
// ClickHouse grid reuses the caller's SeriesEnd rather than re-evaluating "now"), so the series
// comparison is a trivial empty-vs-empty agreement — exactly as it is for the DST test — while
// the headline/pages/dimension cards this regression is actually about read raw `events`
// directly in both engines, with no NOW() clamp, and so are fully exercised either way.
func TestCHDashboardLegacyDurationNullVisibleDurationEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()

	// * Next year's 7 and 8 December: always after now in every zone, with no DST change between them. On today's own
	// * calendar days (6 to 9 December, either side of a zone's midnight) the fixture moves to the 14th and 15th: a
	// * series clamped to now then held today's real bucket beside the fixture's, and the comparison failed every run
	// * on 7 December 2026.
	now := time.Now()
	year := now.Year() + 1
	first := 7
	if now.Month() == time.December && now.Day() >= 6 && now.Day() <= 9 {
		first = 14
	}
	day1 := bruDate(year, time.December, first)
	day2 := bruDate(year, time.December, first+1)
	// rrSetup only pre-creates the current/previous-2-months partitions (today's real month and
	// two back) — this fixture's December dates need their own, the same way rrSetup creates
	// its own. months_ahead is computed from the REAL current month, so the partition lands on
	// the fixture's month whenever the suite runs.
	monthsAhead := int((year-now.Year())*12 + (int(time.December) - int(now.Month())))
	if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, monthsAhead); err != nil {
		t.Fatalf("create partition (months_ahead=%d): %v", monthsAhead, err)
	}

	// day1: a bounce with ONLY the legacy wall-clock beacon (the production shape that
	// disagreed), alongside one with BOTH legacy columns present (the shape that never needed
	// the fix) — mixed on purpose, since production never carries the buggy shape alone.
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "legacy-bounce", visitorID: "legacy-bounce-v", path: "/legacy-bounce", country: "BE",
		ts: day1.Add(10 * time.Hour), duration: rrF64(450)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "legacy-both", visitorID: "legacy-both-v", path: "/legacy-both", country: "BE",
		ts: day1.Add(11 * time.Hour), duration: rrF64(1000), visibleDuration: rrF64(200)})

	// day2: a two-page visit whose FIRST (non-last) page carries the buggy shape — proving the
	// fix also corrects the gap-capped branch, not just the last-page branch above — plus a
	// true no-beacon page that must stay unmeasured under both engines.
	gapFirst := rrSeedEvent(t, c, siteID, rrEvent{sessionID: "legacy-gap", visitorID: "legacy-gap-v", path: "/legacy-gap-a", country: "BE",
		ts: day2.Add(9 * time.Hour), duration: rrF64(50)})
	_ = gapFirst
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "legacy-gap", visitorID: "legacy-gap-v", path: "/legacy-gap-b", country: "BE",
		ts: day2.Add(9*time.Hour + 500*time.Second), engagedDuration: rrF64(30)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "legacy-nodata", visitorID: "legacy-nodata-v", path: "/legacy-nodata", country: "BE",
		ts: day2.Add(12 * time.Hour)})

	ch := chRawConn(t)
	chLoadSiteFixture(t, c, ch, siteID)

	// Single-day range: only legacy-bounce/legacy-both are in scope.
	day1End := day1.AddDate(0, 0, 1).Add(-time.Microsecond)
	for _, interval := range []string{"hour", "day"} {
		dash := chBuildExplicit(t, cc, siteID, day1, day1End, interval, 10, false)
		p224vCompareEverything(t, ctx, c, siteID, day1, day1End, rrTZ, interval, 10, 250, 100, false, dash)
	}

	// Belt and suspenders on the single-day range: both day-1 visits are single-page bounces
	// with no gap to fall back on, so this pins the ELSE (RowDwellExpr-direct) arm of
	// PageTimeExpr exactly — the arm the production divergence was found on. A bug that
	// happened to affect both engines identically would still pass the oracle comparison above;
	// this catches that case by naming the number the fix is actually for.
	day1Dash := chBuildExplicit(t, cc, siteID, day1, day1End, "day", 10, false)
	if day1Dash.Stats.DurationMeasuredVisits != 2 {
		t.Errorf("day-1 duration_measured_visits: got %d, want 2 (legacy-bounce and legacy-both must both be measured)",
			day1Dash.Stats.DurationMeasuredVisits)
	}
	if day1Dash.Stats.AvgDuration == nil {
		t.Fatal("day-1 avg_duration: got nil, want a measured value (legacy-bounce's duration-only beacon must not read as unmeasured)")
	} else if got, want := *day1Dash.Stats.AvgDuration, (450.0+200.0)/2; got < want-1e-6 || got > want+1e-6 {
		// legacy-bounce: LEAST(450, NULL, 1800) ignoring NULL = 450. legacy-both:
		// LEAST(1000, 200, 1800) = 200. Average of two single-page-visit totals = 325.
		t.Errorf("day-1 avg_duration: got %v, want %v (450 from legacy-bounce, 200 from legacy-both)", got, want)
	}

	// Multi-day range: both days in scope, including the gap-capped branch and the true
	// no-beacon page.
	rangeEnd := day2.AddDate(0, 0, 1).Add(-time.Microsecond)
	for _, interval := range []string{"hour", "day"} {
		dash := chBuildExplicit(t, cc, siteID, day1, rangeEnd, interval, 10, false)
		p224vCompareEverything(t, ctx, c, siteID, day1, rangeEnd, rrTZ, interval, 10, 250, 100, false, dash)
	}

	// Belt and suspenders on the multi-day range, isolating legacy-gap. TopPage.AvgDuration is
	// NOT this one row's own PageTimeExpr — GetTopPages' dimensionRatesBreakdown reports the
	// average WHOLE-VISIT duration of every visit that touched the page (pages_table.go's own
	// doc comment on dimensionRatesQuery), so legacy-gap's single visit sets this value for
	// BOTH of its pages. Its first page (the buggy shape) is NOT the visit's last page, so
	// PageTimeExpr takes the OTHER arm (least(coalesce(RowDwell, gap), gap)): fixed, RowDwell =
	// LEAST(50, NULL, 1800) ignoring NULL = 50, gap = 500s, page_time = LEAST(50, 500) = 50. Its
	// second page is an ordinary engaged-duration beacon and the visit's last page, so its own
	// page_time is exactly 30. The visit's total — and so both pages' AvgDuration — is therefore
	// 50 + 30 = 80, never the unbounded 500 + 30 = 530 the old expression produced by silently
	// discarding the legacy estimate and falling back to the raw inter-page gap.
	rangeDash := chBuildExplicit(t, cc, siteID, day1, rangeEnd, "day", 10, false)
	foundGapPage := false
	for _, p := range rangeDash.TopPages {
		if p.Path == "/legacy-gap-a" {
			foundGapPage = true
			if p.AvgDuration == nil {
				t.Error("legacy-gap-a avg_duration: got nil, want 80 (measured via the legacy beacon, not the raw inter-page gap)")
			} else if got, want := *p.AvgDuration, 80.0; got < want-1e-6 || got > want+1e-6 {
				t.Errorf("legacy-gap-a avg_duration: got %v, want %v (530 would mean the fix regressed: pv1 wrongly capped to the raw 500s gap)", got, want)
			}
		}
	}
	if !foundGapPage {
		t.Error("/legacy-gap-a is missing from the ClickHouse engine's pages card entirely")
	}
}

// TestCHDashboardSessionCrossingSiteLocalMidnight is the regression for the production 204-day
// equivalence check's third finding (the two NULL-semantics rounds above were the first two):
// ClickHouse disagreed with Postgres on avg_duration for days whose legacy (pre-26-08-2026,
// UTC-rotating session_id) sessions span a site-local midnight — measured live as 175.855 vs
// 176.309 on one production day, and 957.3 vs 284.0 on another.
//
// Root cause: see buildCHMarksSQL's own doc comment on day_next_ts/day_page_time
// (today_single_pass_ch_sql.go). Postgres's unfiltered day-series card (GetTimeSeriesStats,
// stats.go) never recomputes a closed day from raw events — it reads a stored daily_stats/
// dashboard_daily row, and EVERY writer of that row (aggregator.go's aggregateSite, rollups.go's
// buildRollupTempTables) runs its own `ordered_events` CTE bounded to JUST that one site-local
// day. A visit that genuinely continues past midnight (a real session_id either side — true
// before 26-08-2026, when rotation was UTC- not site-local-timed) is invisible to the day-D
// aggregation run beyond day D's own rows: the last pageview before midnight has a NULL next_ts
// inside that CTE even though a real next page exists, so it is priced at its own RowDwell
// (uncapped by any gap) rather than gap-capped against a page the day-D run structurally cannot
// see. ClickHouse's ch_marks has no day boundary at all (its window spans the whole requested
// range) and, before this fix, used the TRUE next_ts — gap-capping that same row against the real
// post-midnight page, a smaller, wrong number for that day alone. pageviews/visitors/bounce_rate/
// visits all already agreed (the boundary determination itself — is_first/is_last/vid — was never
// in dispute); only the duration that one row contributes to ITS OWN day was wrong.
//
// Fixture shapes, both explicitly named by the production finding:
//   - "mid-under": one VISIT crossing midnight, gap 900s (UNDER the 1800s visit-boundary
//     threshold) — a legacy (duration set, visible_duration/engaged_duration NULL) 1200s page at
//     23:50, then a v1.2.0+ engaged-duration page at 00:05. The 23:50 page is where the
//     divergence lives: day-clipped, it has no visible next page and is priced at its own 1200s;
//     un-fixed ClickHouse capped it to the real 900s gap. The same session continues with a
//     second, entirely post-midnight visit (two more pages, gap 300s) so day 2's own numbers are
//     built from more than one visit too.
//   - "mid-over": one SESSION, two VISITS straddling midnight via a gap (6000s) already OVER
//     threshold at the boundary itself — a control: an over-threshold gap lands in the same place
//     whichever side of it is clipped, so day-clipping must NOT change this visit's numbers.
//
// Compared at every grain the task names: the multi-day CLOSED range and each SINGLE day alone,
// every card, via p224vCompareEverything at HOUR grain (the headline/dimension/page/entry-exit/
// campaign/goal/scroll cards and the hour series never clip at a day boundary on either engine —
// Postgres's own hour branch and rollups.go's rollup_hour_slices both bucket an already
// whole-day-unclipped LAG/LEAD pass, exactly like ch_marks already does — so hour grain is not
// where this bug lives and serves as the "nothing else regressed" check). The card actually in
// dispute — the day series itself — is asserted directly against GetStatsForDateRange called
// with each single day's own bounds: the exact oracle the production measurement showed the
// stored daily_stats row, the per-card range series and the single-day raw headline all three
// already agree on (see this fix's own doc comment). GetTimeSeriesStats is deliberately NOT used
// as the day-series oracle here, unlike every hour comparison above: its unfiltered day branch
// reads daily_stats/dashboard_daily directly for a closed day, which no aggregator run has ever
// populated for this fixture, and would silently read a zero row for a reason that has nothing to
// do with this fix — TestCHDashboardLegacyDurationNullVisibleDurationEquivalence's own header
// comment documents the identical trap from the other direction (future dates, to keep the day
// series a trivial empty-vs-empty match); a historical range is required HERE instead, because
// only a closed range exercises ClickHouse's own day_grid at all (today_single_pass_ch_sql.go's
// doc comment on SeriesEnd).
func TestCHDashboardSessionCrossingSiteLocalMidnight(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()

	// Comfortably in the past (never "today"), well inside rrSetup's own current/-1/-2-month
	// partitions, and far enough back that neither day can itself be "today" under any site
	// timezone offset.
	day1 := rrDayStart(5)
	day2 := rrDayStart(4)
	day1End := rrLiveEnd(day1)
	day2End := rrLiveEnd(day2)

	// "mid-under": one visit crossing midnight, gap 900s (< 1800s) — the page at 23:50 is where
	// the divergence lives.
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "mid-under", visitorID: "mid-under-v", path: "/before", country: "BE",
		ts: day1.Add(23*time.Hour + 50*time.Minute), duration: rrF64(1200)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "mid-under", visitorID: "mid-under-v", path: "/after", country: "BE",
		ts: day2.Add(5 * time.Minute), engagedDuration: rrF64(40)})
	// Same session, a second, entirely post-midnight visit (gap from "/after": 2700s > 1800s).
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "mid-under", visitorID: "mid-under-v", path: "/third", country: "BE",
		ts: day2.Add(50 * time.Minute), duration: rrF64(150)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "mid-under", visitorID: "mid-under-v", path: "/fourth", country: "BE",
		ts: day2.Add(55 * time.Minute), engagedDuration: rrF64(22)})

	// "mid-over": one session, two visits, the boundary gap itself (6000s) already over
	// threshold either side of clipping — must NOT regress.
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "mid-over", visitorID: "mid-over-v", path: "/over-before", country: "FR",
		ts: day1.Add(23 * time.Hour), duration: rrF64(300)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "mid-over", visitorID: "mid-over-v", path: "/over-after", country: "FR",
		ts: day2.Add(40 * time.Minute), duration: rrF64(77)})

	ch := chRawConn(t)
	chLoadSiteFixture(t, c, ch, siteID)

	// ─── multi-day CLOSED range: every card, hour grain ──────────────────────────────────────
	dashRange := chBuildExplicit(t, cc, siteID, day1, day2End, "hour", 10, false)
	p224vCompareEverything(t, ctx, c, siteID, day1, day2End, rrTZ, "hour", 10, 250, 100, false, dashRange)

	// ─── each single day alone: every card, hour grain ───────────────────────────────────────
	for _, day := range []struct{ start, end time.Time }{{day1, day1End}, {day2, day2End}} {
		dashDay := chBuildExplicit(t, cc, siteID, day.start, day.end, "hour", 10, false)
		p224vCompareEverything(t, ctx, c, siteID, day.start, day.end, rrTZ, "hour", 10, 250, 100, false, dashDay)
	}

	// ─── the card actually in dispute: the day series' own per-day values, over the SAME
	// multi-day range, against the day-clipped GetStatsForDateRange oracle ────────────────────
	dashDaySeries := chBuildExplicit(t, cc, siteID, day1, day2End, "day", 10, false)
	if len(dashDaySeries.DailyStats) != 2 {
		t.Fatalf("day series: got %d buckets, want 2", len(dashDaySeries.DailyStats))
	}
	for i, day := range []struct{ start, end time.Time }{{day1, day1End}, {day2, day2End}} {
		want, err := c.GetStatsForDateRange(ctx, siteID, day.start, day.end, rrTZ)
		if err != nil {
			t.Fatalf("GetStatsForDateRange(day %d): %v", i, err)
		}
		got := dashDaySeries.DailyStats[i]
		if got.Pageviews != want.Pageviews || got.Visitors != want.Visitors {
			t.Errorf("day[%d] (%s): pageviews/visitors got=(%d,%d) want=(%d,%d)",
				i, day.start.Format("2006-01-02"), got.Pageviews, got.Visitors, want.Pageviews, want.Visitors)
		}
		if got.Visits == nil || *got.Visits != want.Visits {
			t.Errorf("day[%d].visits: got=%v want=%d", i, got.Visits, want.Visits)
		}
		p224vExactFloats(t, fmt.Sprintf("day[%d].bounce_rate", i), got.BounceRate, want.BounceRate)
		p224vFloatsClose(t, fmt.Sprintf("day[%d].avg_duration", i), got.AvgDuration, want.AvgDuration)
	}

	// Belt and suspenders, same discipline as TestCHDashboardLegacyDurationNullVisibleDurationEquivalence:
	// name the EXACT number this fix is for, so a bug that happened to affect both the ClickHouse
	// day series AND this test's own GetStatsForDateRange oracle identically cannot hide behind
	// the comparison above. day1's two visits, clipped to day1 alone the way the real aggregator/
	// daily_stats writer clips: "/before" alone (next_ts NULL inside day1's own clip — legacy
	// RowDwell = LEAST(1200, 1200, 1800) = 1200, UNCAPPED by the 900s gap to "/after" the clipped
	// reader never sees) and "/over-before" alone (RowDwell = LEAST(300, 300, 1800) = 300, the
	// same value with or without clipping, since its own gap to "/over-after" is already over
	// 1800s regardless). avg_duration = (1200 + 300) / 2 = 750. Before this fix, ClickHouse's
	// un-clipped page_time capped "/before" to its real 900s gap, reporting (900 + 300) / 2 = 600.
	day1Dash := dashDaySeries.DailyStats[0]
	if day1Dash.AvgDuration == nil {
		t.Fatal("day1 avg_duration: got nil, want 750 (both visits have a measured legacy beacon)")
	} else if got, want := *day1Dash.AvgDuration, 750.0; got < want-1e-6 || got > want+1e-6 {
		t.Errorf("day1 avg_duration: got %v, want %v (600 would mean the midnight-crossing page was wrongly gap-capped to 900 instead of its own 1200s RowDwell)", got, want)
	}
}

// TestCHDashboardFilteredDaySeriesSessionCrossingSiteLocalMidnight is the regression for the
// auditor finding on TestCHDashboardSessionCrossingSiteLocalMidnight's own fix (b11c9d99/
// c115598c): day_page_time (the day-clip fix) was wired into the day series' non-uniform regroup
// UNCONDITIONALLY, with no awareness of whether a dimension filter is active. Postgres's
// UNFILTERED day branch (GetTimeSeriesStats, stats.go) is the ONLY one that ever reads a
// day-clipped stored row (daily_stats/dashboard_daily, written one site-local day at a time by
// aggregator.go's aggregateSite / rollups.go's buildRollupTempTables) — its FILTERED day branch
// (stats.go's own `if len(filters) > 0` block) is always computed LIVE, with its own
// `ordered_events` CTE spanning the WHOLE requested range unclipped, exactly like the
// hour/week/month branches (it only buckets by day afterward). Reading day_page_time
// unconditionally therefore introduced a NEW ClickHouse≠Postgres divergence, for a mainstream
// usage pattern (a filtered multi-day dashboard view) that did not exist before that fix — and no
// test in the suite could have caught it: the one pre-existing filtered-equivalence test
// (chdash_scale_range_filtered_test.go's TestCHDashboardScaleFilteredEquivalence) only ever
// builds at "hour" grain, and its own day-series comparator (p224vCompareEverythingFiltered)
// checks GetTimeSeriesStats' Pageviews/Visitors at that hour grain alone, never AvgDuration at
// any grain.
//
// Fix: buildTodaySinglePassCHFinalQuery reads day_page_time for the day series ONLY when
// sessionScopeSQL == "" (no active filter — the exact signal chfilter.Compile and its callers
// already use, per that call site's own doc comment), and the unclipped page_time otherwise —
// matching Postgres's own unfiltered/filtered day-branch split exactly.
//
// Reuses TestCHDashboardSessionCrossingSiteLocalMidnight's own "mid-under"/"mid-over" fixture
// shapes and numbers verbatim (same root cause), filtered to country=BE — which selects
// "mid-under" alone and must exclude "mid-over" (country=FR) from every card, including the day
// series, proving the filter's row-level WHERE reaches the day series' own regroup exactly as it
// does every other card. Compared the same way the unfiltered test is: every card at hour grain
// (the "nothing else regressed" half, via p224vCompareEverythingFiltered, across the multi-day
// range and each single day alone), then the day series itself asserted directly against
// GetTimeSeriesStats called with the SAME filter and each single day's own bounds — the live
// oracle Postgres's filtered day branch always uses (unlike the unfiltered test's
// GetStatsForDateRange, which stands in for a day-clipped daily_stats row no aggregator run ever
// wrote for this fixture; GetTimeSeriesStats' own filtered branch has no such dependency, because
// it is never day-clipped in the first place).
func TestCHDashboardFilteredDaySeriesSessionCrossingSiteLocalMidnight(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()

	day1 := rrDayStart(7)
	day2 := rrDayStart(6)
	day1End := rrLiveEnd(day1)
	day2End := rrLiveEnd(day2)

	// "mid-under": one visit crossing midnight, gap 900s (< 1800s), country=BE — the page at
	// 23:50 is where the divergence lives. Same shape and numbers as
	// TestCHDashboardSessionCrossingSiteLocalMidnight's own fixture (minus that test's second,
	// entirely-post-midnight visit, which this test does not need).
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "f-mid-under", visitorID: "f-mid-under-v", path: "/before", country: "BE",
		ts: day1.Add(23*time.Hour + 50*time.Minute), duration: rrF64(1200)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "f-mid-under", visitorID: "f-mid-under-v", path: "/after", country: "BE",
		ts: day2.Add(5 * time.Minute), engagedDuration: rrF64(40)})

	// "mid-over": a DIFFERENT country (FR), otherwise the same crossing-midnight shape — the
	// country=BE filter below must exclude it from every card, including the day series. If the
	// filter's row-level WHERE ever stopped reaching the day series' own ch_marks/ch_nu read, this
	// visit's rows would leak into day1/day2's numbers and the comparisons below would catch it.
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "f-mid-over", visitorID: "f-mid-over-v", path: "/over-before", country: "FR",
		ts: day1.Add(23 * time.Hour), duration: rrF64(300)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "f-mid-over", visitorID: "f-mid-over-v", path: "/over-after", country: "FR",
		ts: day2.Add(40 * time.Minute), duration: rrF64(77)})

	ch := chRawConn(t)
	chLoadSiteFixture(t, c, ch, siteID)

	filters := []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}}

	// ─── multi-day CLOSED range, filtered: every card, hour grain ───────────────────────────────
	dashRange := chBuildExplicitFiltered(t, cc, siteID, day1, day2End, "hour", 10, false, filters)
	p224vCompareEverythingFiltered(t, ctx, c, siteID, day1, day2End, filters, 10, 250, 100, dashRange)

	// ─── each single day alone, filtered: every card, hour grain ────────────────────────────────
	for _, day := range []struct{ start, end time.Time }{{day1, day1End}, {day2, day2End}} {
		dashDay := chBuildExplicitFiltered(t, cc, siteID, day.start, day.end, "hour", 10, false, filters)
		p224vCompareEverythingFiltered(t, ctx, c, siteID, day.start, day.end, filters, 10, 250, 100, dashDay)
	}

	// ─── the card actually in dispute: the FILTERED day series' own per-day AvgDuration, over the
	// SAME multi-day range, against GetTimeSeriesStats' own filtered day branch — the LIVE,
	// never-day-clipped oracle Postgres always uses once a filter is active ──────────────────────
	dashDaySeries := chBuildExplicitFiltered(t, cc, siteID, day1, day2End, "day", 10, false, filters)
	if len(dashDaySeries.DailyStats) != 2 {
		t.Fatalf("filtered day series: got %d buckets, want 2", len(dashDaySeries.DailyStats))
	}
	want, err := c.GetTimeSeriesStats(ctx, siteID, day1, day2End, "day", filters, rrTZ)
	if err != nil {
		t.Fatalf("GetTimeSeriesStats: %v", err)
	}
	if len(want) != 2 {
		t.Fatalf("oracle filtered day series: got %d buckets, want 2", len(want))
	}
	for i := range want {
		g, w := dashDaySeries.DailyStats[i], want[i]
		if g.Pageviews != w.Pageviews || g.Visitors != w.Visitors {
			t.Errorf("filtered day[%d]: pageviews/visitors ch=(%d,%d) postgres=(%d,%d)", i, g.Pageviews, g.Visitors, w.Pageviews, w.Visitors)
		}
		p224vFloatsClose(t, fmt.Sprintf("filtered day[%d].avg_duration", i), g.AvgDuration, w.AvgDuration)
	}

	// Belt and suspenders beyond the oracle comparison, same discipline as
	// TestCHDashboardSessionCrossingSiteLocalMidnight: name the EXACT number this fix is for, so a
	// bug that happened to affect both the ClickHouse day series AND this test's own
	// GetTimeSeriesStats oracle identically cannot hide behind the comparison above. country=BE
	// selects "mid-under" alone for day1 — its "/before" page is the only row day1 sees. Fixed
	// (the day series reads the unclipped `page_time` once a filter is active, exactly like
	// Postgres's own live filtered branch), that row is gap-capped against the real next page
	// across midnight: LEAST(1200, 900) = 900. Before this fix, the day series read
	// `day_page_time` unconditionally, which has no visible next page across this statement's own
	// day boundary and prices the row at its uncapped 1200s RowDwell instead — exactly the 1200
	// this probe measured live before the fix (see this commit's own message for the measurement).
	day1Dash := dashDaySeries.DailyStats[0]
	if day1Dash.AvgDuration == nil {
		t.Fatal("filtered day1 avg_duration: got nil, want 900 (mid-under's /before has a measured legacy beacon)")
	} else if got, want := *day1Dash.AvgDuration, 900.0; got < want-1e-6 || got > want+1e-6 {
		t.Errorf("filtered day1 avg_duration: got %v, want %v (1200 would mean the day-clip fix wrongly applied to a filtered build)", got, want)
	}
}
