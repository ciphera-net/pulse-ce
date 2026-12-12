package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// PULSE-282 Track A5/A13 — the time-series routes' own equivalence suite.
// ══════════════════════════════════════════════════════════════════════════════════════════════
//
// GetDailyStatsHandler (internal/api/stats.go) is the ONE handler behind both `/sites/:id/daily`
// (A5's Peak Hours, interval=hour) and `/public/sites/:id/daily` (A13, the share surface's own
// twin — clampPublicScopedInterval forces it to interval=day). Its leaf, GetTimeSeriesStats, and
// the ClickHouse statement's own "series"/"series_day" cards (today_single_pass_ch_sql.go) are
// what internal/api's chread_series.go routes between.
//
// Hour-grain series equivalence against GetTimeSeriesStats is ALREADY proven exhaustively across
// every hard case this package carries — p224vCompareEverything/p224vCompareEverythingFiltered
// (today_single_pass_pulse224_verification_test.go) diff dash.DailyStats against
// c.GetTimeSeriesStats(..., "hour", filters, tz) on every DST/midnight-crossing/exclusion/
// conviction/tie/NULL-beacon/legacy-row fixture in chdash_hardcases_test.go, filtered and not.
// What THIS file adds, specific to A5/A13's own surface:
//
//  1. The DAY-GRAIN, UNFILTERED, multi-day (closed-day) oracle. GetTimeSeriesStats' unfiltered
//     day branch reads PAST days from daily_stats/dashboard_daily (stats.go's own pastStatsCTE) —
//     calling it directly over a range spanning a CLOSED day would compare ClickHouse's live,
//     correct answer against a Postgres oracle reading a table no aggregator has EVER written to
//     in a fresh test fixture (always zero), which is not an equivalence proof at all. The design
//     this plan is built on says exactly what the oracle must be instead: "equal to the Postgres
//     raw per-card definitions (the GetStatsForDateRange family...), never the per-card series
//     that reads frozen daily_stats rows" (03-10-2026-clickhouse-fast-multiday-design.md §1.5) —
//     chSeriesCloseDayOracle below builds exactly that, one GetStatsForDateRange call per day, the
//     SAME construction chdash_hardcases_test.go's own
//     TestCHDashboardSessionCrossingSiteLocalMidnight already uses for its own day-series check.
//  2. "Visits NULL when visitors = 0" pinned explicitly for a genuine GAP bucket at BOTH grains —
//     not a shape any existing hard-case fixture happens to need, since none of them leaves an
//     entirely empty bucket inside an otherwise-active range.
//  3. A guard-mutation check tying chread_equivalence_harness_test.go's own reusable
//     chreadGuardClauses/chreadGuardHeadline/chreadAssertGuardMatters to the SERIES card's own
//     extraction specifically (its hour-bucket sum), rather than only the headline every existing
//     guard-mutation test already covers — proving the excluded/convicted guards the series card
//     shares with every other card actually reach its own per-bucket GROUP BY, not merely the
//     separate headline computation.
//
// Reuses rrSetup/rrSeedEvent/rrEvent/rrDayStart/rrLiveEnd/mustMarkExcluded/mustMarkConvicted
// (rollup_reader_equivalence_test.go, chdash_hardcases_test.go) and chClient/chRawConn/
// chLoadSiteFixture/chBuildExplicit/chBuildExplicitFiltered (chdash_test_helper_test.go,
// chdash_hardcases_test.go) — no new test infrastructure of its own.

// chSeriesCloseDayOracle builds a day-grain series oracle for days (each already resolved to its
// own [start, end] half-open-ish window, rrLiveEnd's own convention) from PER-DAY
// GetStatsForDateRange calls — see this file's header comment for why GetTimeSeriesStats' own
// unfiltered day branch cannot serve as the oracle for a CLOSED day in a fresh fixture.
// Reproduces the LEFT JOIN null-semantics every day/hour series branch in this package already
// follows: a day with zero pageviews reports Visits=nil, never 0 ("visits NULL when visitors =
// 0" — today_single_pass.go's own doc comment; every bucket SELECT in stats.go leaves
// `s.visits`/`d.visits` un-COALESCEd for exactly this reason, only pageviews/visitors are
// COALESCEd to 0).
func chSeriesCloseDayOracle(t *testing.T, ctx context.Context, c *database.Client, siteID string, days []struct{ start, end time.Time }) []*database.DailyStat {
	t.Helper()
	out := make([]*database.DailyStat, len(days))
	for i, d := range days {
		stats, err := c.GetStatsForDateRange(ctx, siteID, d.start, d.end, rrTZ)
		if err != nil {
			t.Fatalf("GetStatsForDateRange(day %d): %v", i, err)
		}
		bucket := &database.DailyStat{
			Date: d.start, Pageviews: stats.Pageviews, Visitors: stats.Visitors,
			BounceRate: stats.BounceRate, AvgDuration: stats.AvgDuration,
			AvgScrollDepth: stats.AvgScrollDepth, AvgVisibleDuration: stats.AvgVisibleDuration,
		}
		if stats.Pageviews > 0 {
			v := stats.Visits
			bucket.Visits = &v
		}
		out[i] = bucket
	}
	return out
}

// chSeriesAssertBucketsEqual diffs got against want bucket-by-bucket: date, pageviews, visitors,
// the Visits nullness/value pair, and the two float fields at the SAME tolerances every other
// series comparison in this package already uses (p224vExactFloats/p224vFloatsClose's own
// shape, reimplemented inline here rather than imported — those two are unexported helpers of
// today_single_pass_pulse224_verification_test.go, same package, so a plain call would work, but
// this file keeps its own tiny copies to stay self-contained the way chread_lists_equivalence_test.go
// does for its own comparison helpers).
func chSeriesAssertBucketsEqual(t *testing.T, label string, got, want []*database.DailyStat) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: bucket count ch=%d want=%d", label, len(got), len(want))
	}
	for i := range want {
		g, w := got[i], want[i]
		if !g.Date.Equal(w.Date) || g.Pageviews != w.Pageviews || g.Visitors != w.Visitors {
			t.Errorf("%s[%d]: ch=%+v want=%+v", label, i, g, w)
		}
		if (g.Visits == nil) != (w.Visits == nil) {
			t.Errorf("%s[%d].visits nullness: ch=%v want=%v", label, i, g.Visits, w.Visits)
			continue
		}
		if g.Visits != nil && *g.Visits != *w.Visits {
			t.Errorf("%s[%d].visits: ch=%d want=%d", label, i, *g.Visits, *w.Visits)
		}
		if (g.BounceRate == nil) != (w.BounceRate == nil) {
			t.Errorf("%s[%d].bounce_rate nullness: ch=%v want=%v", label, i, g.BounceRate, w.BounceRate)
		} else if g.BounceRate != nil && *g.BounceRate != *w.BounceRate {
			t.Errorf("%s[%d].bounce_rate: ch=%v want=%v", label, i, *g.BounceRate, *w.BounceRate)
		}
		if (g.AvgDuration == nil) != (w.AvgDuration == nil) {
			t.Errorf("%s[%d].avg_duration nullness: ch=%v want=%v", label, i, g.AvgDuration, w.AvgDuration)
		} else if g.AvgDuration != nil {
			diff := *g.AvgDuration - *w.AvgDuration
			if diff < -1e-6 || diff > 1e-6 {
				t.Errorf("%s[%d].avg_duration: ch=%v want=%v", label, i, *g.AvgDuration, *w.AvgDuration)
			}
		}
	}
}

// ─── Hour grain: a genuine gap bucket, unfiltered ──────────────────────────────────────────────

// TestCHSeriesHourGrainVisitsNullOnEmptyBucket seeds two hours of activity on an explicit, past,
// closed day with at least one entirely empty hour between them, and asserts BOTH engines agree
// every bucket's Pageviews/Visitors/Visits — specifically that the empty bucket's Visits comes
// back nil on both sides, never 0 (A5's own "visits NULL when visitors = 0" constraint).
func TestCHSeriesHourGrainVisitsNullOnEmptyBucket(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()

	day := rrDayStart(9)
	end := rrLiveEnd(day)

	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "gap-s1", visitorID: "gap-v1", path: "/a", country: "BE",
		ts: day.Add(3 * time.Hour), engagedDuration: rrF64(8)})
	// Hours 4-13 are a deliberate gap — no events at all.
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "gap-s2", visitorID: "gap-v2", path: "/b", country: "BE",
		ts: day.Add(14 * time.Hour), engagedDuration: rrF64(4)})

	ch := chRawConn(t)
	chLoadSiteFixture(t, c, ch, siteID)

	want, err := c.GetTimeSeriesStats(ctx, siteID, day, end, "hour", nil, rrTZ)
	if err != nil {
		t.Fatalf("GetTimeSeriesStats: %v", err)
	}

	foundGap := false
	for _, w := range want {
		if w.Pageviews == 0 {
			foundGap = true
			if w.Visits != nil {
				t.Fatalf("oracle fixture bug: an empty hour bucket must itself report Visits=nil, got %d", *w.Visits)
			}
		}
	}
	if !foundGap {
		t.Fatal("fixture bug: no empty hour bucket in range — this test proves nothing about the NULL-visits rule")
	}

	dash := chBuildExplicit(t, cc, siteID, day, end, "hour", 10, false)
	chSeriesAssertBucketsEqual(t, "hour", dash.DailyStats, want)
}

// ─── Hour grain: filtered, a gap bucket under the filter too ───────────────────────────────────

// TestCHSeriesHourGrainFilteredVisitsNullOnEmptyBucket is the filtered twin: a country=BE filter
// excludes a whole hour's worth of FR activity, leaving it empty under the filter even though raw
// events exist in it — proving the Visits-nullness rule is computed POST-filter, not from the
// unfiltered row count.
func TestCHSeriesHourGrainFilteredVisitsNullOnEmptyBucket(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()

	day := rrDayStart(8)
	end := rrLiveEnd(day)

	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "fgap-s1", visitorID: "fgap-v1", path: "/a", country: "BE",
		ts: day.Add(3 * time.Hour), engagedDuration: rrF64(8)})
	// Real activity in hour 9, but a DIFFERENT country — filtered out entirely, so hour 9 must
	// report as empty (Visits=nil) under the filter despite having raw rows.
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "fgap-fr", visitorID: "fgap-fr-v", path: "/fr", country: "FR",
		ts: day.Add(9 * time.Hour), engagedDuration: rrF64(6)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "fgap-s2", visitorID: "fgap-v2", path: "/b", country: "BE",
		ts: day.Add(14 * time.Hour), engagedDuration: rrF64(4)})

	ch := chRawConn(t)
	chLoadSiteFixture(t, c, ch, siteID)

	filters := []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}}

	want, err := c.GetTimeSeriesStats(ctx, siteID, day, end, "hour", filters, rrTZ)
	if err != nil {
		t.Fatalf("GetTimeSeriesStats: %v", err)
	}
	hour9Idx := -1
	for i, w := range want {
		if w.Date.Hour() == 9 {
			hour9Idx = i
		}
	}
	if hour9Idx < 0 {
		t.Fatal("fixture bug: hour 9 bucket not found in range")
	}
	if want[hour9Idx].Pageviews != 0 || want[hour9Idx].Visits != nil {
		t.Fatalf("oracle fixture bug: filtered hour 9 must be empty (FR row filtered out), got pageviews=%d visits=%v",
			want[hour9Idx].Pageviews, want[hour9Idx].Visits)
	}

	dash := chBuildExplicitFiltered(t, cc, siteID, day, end, "hour", 10, false, filters)
	chSeriesAssertBucketsEqual(t, "filtered hour", dash.DailyStats, want)
}

// ─── Day grain: unfiltered, multi-day CLOSED range, a gap day included ─────────────────────────

// TestCHSeriesDayGrainCloseDaysEquivalenceWithAGapDay proves the UNFILTERED day series over a
// 3-day, entirely-closed range against chSeriesCloseDayOracle (per-day GetStatsForDateRange — see
// this file's header for why GetTimeSeriesStats' own day branch cannot be the oracle here), with
// the MIDDLE day left entirely empty — "visits NULL when visitors = 0" at day grain, the shape
// A13's real `period=yesterday`/`7d`/`30d` windows exercise once Track B's per-day state admits
// them past DASHBOARD_CH_MAX_RANGE.
func TestCHSeriesDayGrainCloseDaysEquivalenceWithAGapDay(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()

	day1 := rrDayStart(13)
	day2 := rrDayStart(12) // left empty on purpose
	day3 := rrDayStart(11)
	day1End, day2End, day3End := rrLiveEnd(day1), rrLiveEnd(day2), rrLiveEnd(day3)

	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "d1-s1", visitorID: "d1-v1", path: "/a", country: "BE",
		ts: day1.Add(10 * time.Hour), engagedDuration: rrF64(15)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "d1-s2", visitorID: "d1-v2", path: "/b", country: "BE",
		ts: day1.Add(18 * time.Hour), engagedDuration: rrF64(5)})
	// day2: nothing seeded at all — the gap day.
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "d3-s1", visitorID: "d3-v1", path: "/c", country: "BE",
		ts: day3.Add(6 * time.Hour), engagedDuration: rrF64(20)})

	ch := chRawConn(t)
	chLoadSiteFixture(t, c, ch, siteID)

	days := []struct{ start, end time.Time }{{day1, day1End}, {day2, day2End}, {day3, day3End}}
	want := chSeriesCloseDayOracle(t, ctx, c, siteID, days)
	if want[1].Pageviews != 0 || want[1].Visits != nil {
		t.Fatalf("oracle fixture bug: day2 must be empty (Pageviews=0, Visits=nil), got %+v", want[1])
	}

	dash := chBuildExplicit(t, cc, siteID, day1, day3End, "day", 10, false)
	chSeriesAssertBucketsEqual(t, "day", dash.DailyStats, want)
}

// ─── Day grain: filtered, multi-day — ALWAYS live, never daily_stats-dependent ─────────────────

// TestCHSeriesDayGrainFilteredCloseDaysEquivalence is the filtered twin: GetTimeSeriesStats'
// filtered day branch (stats.go's own `if len(filters) > 0` block) computes every bucket LIVE
// from raw events regardless of how old the day is — the SAME oracle shape
// TestCHDashboardFilteredDaySeriesSessionCrossingSiteLocalMidnight already establishes — so it is
// used directly here, unlike the unfiltered test above.
func TestCHSeriesDayGrainFilteredCloseDaysEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()

	day1 := rrDayStart(16)
	day2 := rrDayStart(15)
	day2End := rrLiveEnd(day2)

	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "fd1-be", visitorID: "fd1-be-v", path: "/be1", country: "BE",
		ts: day1.Add(10 * time.Hour), engagedDuration: rrF64(12)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "fd1-fr", visitorID: "fd1-fr-v", path: "/fr1", country: "FR",
		ts: day1.Add(11 * time.Hour), engagedDuration: rrF64(30)})
	// day2 has ONLY an FR row — filtered to country=BE it must come back empty (Visits=nil).
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "fd2-fr", visitorID: "fd2-fr-v", path: "/fr2", country: "FR",
		ts: day2.Add(9 * time.Hour), engagedDuration: rrF64(50)})

	ch := chRawConn(t)
	chLoadSiteFixture(t, c, ch, siteID)

	filters := []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}}

	want, err := c.GetTimeSeriesStats(ctx, siteID, day1, day2End, "day", filters, rrTZ)
	if err != nil {
		t.Fatalf("GetTimeSeriesStats: %v", err)
	}
	if len(want) != 2 {
		t.Fatalf("oracle: got %d day buckets, want 2", len(want))
	}
	if want[1].Pageviews != 0 || want[1].Visits != nil {
		t.Fatalf("oracle fixture bug: day2 must be empty under the BE filter, got %+v", want[1])
	}

	dash := chBuildExplicitFiltered(t, cc, siteID, day1, day2End, "day", 10, false, filters)
	chSeriesAssertBucketsEqual(t, "filtered day", dash.DailyStats, want)
}

// ─── Series readers ask for limit_n = 0 (internal/api's chSeriesArm's own choice) ──────────────

// TestCHSeriesStatementToleratesLimitZero proves the dashboard statement itself never errors, and
// still populates SeriesHour/SeriesDay in full, when `limit_n` is 0 — the exact value
// internal/api's chSeriesArm passes (PULSE-282 Track A5/A13: a series-only reader has no list
// card of its own to size, so it asks for none). In PRODUCTION this is masked by F4's shared
// build always flooring to chdash.SharedBuildListLimit (250) regardless of what any one reader
// asks for (chdash.SharedBuildStore.GetOrBuild's own floor) — but chSeriesArm's OWN direct call
// into the statement, exercised here exactly as sharedBuildOrDirect's "no SharedBuildStore
// configured" branch would run it, must not depend on that floor to be safe: `rn <= 0` in the
// per-dimension ranking SELECTs is ordinary SQL, never a ClickHouse error, and the series cards
// are computed independently of limit_n in the first place (today_single_pass.go's own doc
// comment) — this is the ONE place in this suite that actually dials a real server with 0 rather
// than assuming it from reading the SQL.
func TestCHSeriesStatementToleratesLimitZero(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)

	day := rrDayStart(17)
	end := rrLiveEnd(day)

	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "lz-s1", visitorID: "lz-v1", path: "/a", country: "BE",
		ts: day.Add(5 * time.Hour), engagedDuration: rrF64(9)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "lz-s2", visitorID: "lz-v2", path: "/b", country: "BE",
		ts: day.Add(11 * time.Hour), engagedDuration: rrF64(3)})

	ch := chRawConn(t)
	chLoadSiteFixture(t, c, ch, siteID)

	dash := chBuildExplicit(t, cc, siteID, day, end, "hour", 0, false)
	wantHourBuckets := int(end.Sub(day).Hours()) + 1
	if len(dash.SeriesHour) != wantHourBuckets {
		t.Fatalf("SeriesHour at limit_n=0: got %d buckets, want %d — limit_n must never bound the series card", len(dash.SeriesHour), wantHourBuckets)
	}
	total := 0
	for _, b := range dash.SeriesHour {
		total += b.Pageviews
	}
	if total != 2 {
		t.Fatalf("SeriesHour at limit_n=0: pageviews sum = %d, want 2 — limit_n=0 must not also zero the series data", total)
	}
	if len(dash.TopPages) != 0 {
		t.Fatalf("TopPages at limit_n=0: got %d rows, want 0 (sanity: limit_n really did reach 0, this is not a no-op)", len(dash.TopPages))
	}
}

// ─── Mutation check: the series card's own per-bucket sum, tied to the shared guard infra ─────

// TestCHSeriesHourSumMatchesGuardedHeadline_GuardMutationsBreakAgreement proves the hour series
// card's own SUM across buckets equals a REAL guarded headline count (chreadGuardHeadline,
// chread_equivalence_harness_test.go) for a fixture spreading excluded/convicted rows across
// SEVERAL distinct hour buckets — not just that the headline alone is correct (every other guard-
// mutation test in this package already proves that), but that the per-bucket GROUP BY the
// series card runs never lets an excluded or convicted row land in ITS OWN bucket either. Then
// reuses chreadAssertGuardMatters directly against THIS fixture's own guarded count, so the
// "removing the guard changes the answer" half of the proof is not inherited from a different
// fixture elsewhere in this package.
func TestCHSeriesHourSumMatchesGuardedHeadline_GuardMutationsBreakAgreement(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()

	day := rrDayStart(14)
	end := rrLiveEnd(day)

	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "ser-keep-1", visitorID: "ser-keep-1-v", path: "/keep1", country: "BE",
		ts: day.Add(2 * time.Hour), engagedDuration: rrF64(5)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "ser-keep-2", visitorID: "ser-keep-2-v", path: "/keep2", country: "BE",
		ts: day.Add(9 * time.Hour), engagedDuration: rrF64(5)})
	excludedID := rrSeedEvent(t, c, siteID, rrEvent{sessionID: "ser-excl", visitorID: "ser-excl-v", path: "/excl", country: "BE",
		ts: day.Add(14 * time.Hour)})
	mustMarkExcluded(t, c, excludedID)
	convictedID := rrSeedEvent(t, c, siteID, rrEvent{sessionID: "ser-conv", visitorID: "ser-conv-v", path: "/conv", country: "BE",
		ts: day.Add(20 * time.Hour)})
	mustMarkConvicted(t, c, siteID, "ser-conv", convictedID)

	ch := chRawConn(t)
	chLoadSiteFixture(t, c, ch, siteID)

	wantPV, _ := chreadGuardHeadline(t, ch, siteID, day, end, true, "")
	if wantPV != 2 {
		t.Fatalf("fixture sanity: guarded headline pageviews = %d, want 2 (excluded/convicted rows must not count)", wantPV)
	}

	// Sanity: the Postgres oracle agrees before comparing ClickHouse to it.
	wantSeries, err := c.GetTimeSeriesStats(ctx, siteID, day, end, "hour", nil, rrTZ)
	if err != nil {
		t.Fatalf("GetTimeSeriesStats: %v", err)
	}
	pgSum := 0
	for _, b := range wantSeries {
		pgSum += b.Pageviews
	}
	if pgSum != wantPV {
		t.Fatalf("Postgres series sum = %d, want %d — fixture or oracle itself is broken before ClickHouse is even built", pgSum, wantPV)
	}

	dash := chBuildExplicit(t, cc, siteID, day, end, "hour", 10, false)
	chSum := 0
	for _, b := range dash.DailyStats {
		chSum += b.Pageviews
	}
	if chSum != wantPV {
		t.Fatalf("ClickHouse series card's own hour-bucket sum = %d, want %d (the guarded headline) — an excluded/convicted row leaked into a bucket", chSum, wantPV)
	}

	chreadAssertGuardMatters(t, ch, siteID, day, end, wantPV, "excluded")
	chreadAssertGuardMatters(t, ch, siteID, day, end, wantPV, "convicted")
}
