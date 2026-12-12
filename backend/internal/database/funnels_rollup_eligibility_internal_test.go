package database

// White-box tests (package database, not database_test) for funnelRangeIsRollupEligible
// (funnels_day.go) — the reviewer-found BLOCKER fix: an unfiltered funnel read whose window
// does not start at site-local midnight AND end at a site-local day boundary (period=1h,
// period=24h, any other sub-day or rolling range) used to be dispatched to the rollup/
// day-fan-out path regardless, which can only ever answer in WHOLE days and so silently
// returned the containing day's stats instead of the requested window.
//
// Internal because it reaches funnelRangeIsRollupEligible and getFunnelStatsOptimized
// directly — the regression tests below prove GetFunnelStats' sub-day answer against the
// unexported whole-range function it must now fall back to. Reuses openInternalTestClient /
// seedInternalSite / ensureInternalEventsPartitions / insertInternalFunnelPageview
// (funnels_day_internal_test.go) and addFunnelRollupKindColumn / markFunnelRollupConfirmed /
// insertFakeFunnelDailyRow (funnels_rollup_read_internal_test.go) — same reasoning as those
// files for why this cannot live in the dbtesting-importing database_test package instead.

import (
	"context"
	"testing"
	"time"
)

// TestFunnelRangeIsRollupEligible pins the gate's exact boundary semantics with no database:
// start must be EXACTLY site-local midnight, end must be EXACTLY a site-local day boundary
// (the inclusive end-of-day convention ResolvePeriod/parseDateRange use — next midnight minus
// one microsecond), and any filter disqualifies regardless of alignment.
//
// MUTATION CHECK: loosen the end check to "any to >= one day after from" (dropping the exact
// Equal) and the "midnight start, short end" and "midnight start, one day late" cases below go
// red — both describe a range whose day walk does NOT land exactly on `to`.
func TestFunnelRangeIsRollupEligible(t *testing.T) {
	utc := time.UTC
	brussels, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatalf("load Europe/Brussels: %v", err)
	}

	midnight := time.Date(2026, 9, 10, 0, 0, 0, 0, utc)
	endOfThatDay := midnight.Add(24*time.Hour - time.Microsecond)
	endOfWeek := midnight.AddDate(0, 0, 7).Add(-time.Microsecond) // a "7d"-shaped range

	// 25-10-2026 is the EU DST fall-back date in Europe/Brussels (25-hour local day) — picked so
	// the eligibility walk's AddDate (never Add(24h)) is actually exercised, not just asserted.
	dstMidnight := time.Date(2026, 10, 25, 0, 0, 0, 0, brussels)
	dstEndOfDay := dstMidnight.AddDate(0, 0, 1).Add(-time.Microsecond) // 25h real span

	cases := []struct {
		name       string
		from, to   time.Time
		hasFilters bool
		want       bool
	}{
		{"midnight start, exact end-of-day end: eligible", midnight, endOfThatDay, false, true},
		{"midnight start, 7-day-aligned end: eligible", midnight, endOfWeek, false, true},
		{"DST fall-back day, midnight-to-midnight: eligible", dstMidnight, dstEndOfDay, false, true},
		{"midnight start but FILTERED: not eligible", midnight, endOfThatDay, true, false},
		{"period=1h shape (non-midnight start): not eligible", midnight.Add(19 * time.Hour), midnight.Add(20 * time.Hour), false, false},
		{"period=24h shape (rolling, non-midnight start): not eligible", midnight.Add(5 * time.Hour), midnight.Add(29 * time.Hour), false, false},
		{"midnight start, SHORT end (not a day boundary): not eligible", midnight, midnight.Add(23 * time.Hour), false, false},
		{"midnight start, end one day LATE of the nearest boundary: not eligible", midnight, midnight.Add(25*time.Hour - time.Microsecond), false, false},
		{"to before from: not eligible", midnight, midnight.Add(-time.Hour), false, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var pf PageFilters
			if tc.hasFilters {
				pf.Dimensions = []DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}}
			}
			got := funnelRangeIsRollupEligible(tc.from, tc.to, pf)
			if got != tc.want {
				t.Errorf("funnelRangeIsRollupEligible(%s, %s, filters=%v) = %v, want %v",
					tc.from, tc.to, tc.hasFilters, got, tc.want)
			}
		})
	}
}

// TestFunnelSubDayRangesBypassTheRollupPath is the BLOCKER regression test: GetFunnelStats over
// a period=1h-shaped and a period=24h-shaped (rolling, non-midnight-anchored) window must match
// getFunnelStatsOptimized run over the IDENTICAL [from, to] — the original, pre-lane whole-range
// query — not the wider, whole-day answer the rollup/day-fan-out path can only produce. Each
// fixture plants one entrant INSIDE the requested window and one OUTSIDE it but on the SAME
// calendar day(s), so a day-fan-out answer provably diverges from the correct narrow one: this
// is what makes the equality assertion below a real regression test and not a vacuous one.
//
// MUTATION CHECK: revert funnelRangeIsRollupEligible's call sites in funnels_stats.go to
// `len(filters) == 0` (the pre-fix dispatch) and both subtests go red — GetFunnelStats would
// route through readFunnelStatsMerged and count the "outside the window, same day" entrant too.
func TestFunnelSubDayRangesBypassTheRollupPath(t *testing.T) {
	c := openInternalTestClient(t)
	siteID := seedInternalSite(t, c)
	ensureInternalEventsPartitions(t, c)
	ctx := context.Background()

	steps := []FunnelStep{
		{Order: 0, Name: "Home", Value: "/", Type: "exact"},
		{Order: 1, Name: "Pricing", Value: "/pricing", Type: "exact"},
	}
	funnel, err := c.CreateFunnel(fixtureCtx(ctx), siteID, "subday-eligibility-test", "", steps)
	if err != nil {
		t.Fatalf("create funnel: %v", err)
	}

	// A fixed historical day, well clear of "today" (irrelevant to this gate, but keeps the
	// fixture deterministic) and safely inside the partitions ensureInternalEventsPartitions
	// creates (months -2..+1 around now).
	day0 := time.Now().UTC().Truncate(24 * time.Hour).Add(-20 * 24 * time.Hour)
	day1 := day0.AddDate(0, 0, 1)

	t.Run("1h rolling window", func(t *testing.T) {
		from := day0.Add(19 * time.Hour)
		to := from.Add(1 * time.Hour) // period=1h's shape: now-1h .. now, never midnight-anchored

		insertInternalFunnelPageview(t, c, siteID, "sd1h-in", "/", from.Add(10*time.Minute))
		insertInternalFunnelPageview(t, c, siteID, "sd1h-in", "/pricing", from.Add(15*time.Minute))
		// Same calendar day, well outside [from, to] — must NOT be counted.
		insertInternalFunnelPageview(t, c, siteID, "sd1h-out", "/", day0.Add(10*time.Hour))
		insertInternalFunnelPageview(t, c, siteID, "sd1h-out", "/pricing", day0.Add(10*time.Hour+5*time.Minute))

		want, err := c.getFunnelStatsOptimized(ctx, siteID, steps, from, to, nil)
		if err != nil {
			t.Fatalf("whole-range getFunnelStatsOptimized: %v", err)
		}
		if want.counts[0] != 1 || want.counts[1] != 1 {
			t.Fatalf("fixture self-check: whole-range query over the narrow window should see exactly 1 entrant reaching each step, got %v", want.counts)
		}

		got, err := c.GetFunnelStats(ctx, funnel.ID, siteID, from, to, PageFilters{})
		if err != nil {
			t.Fatalf("GetFunnelStats: %v", err)
		}
		for i := range steps {
			if got.Steps[i].Visitors != want.counts[i] {
				t.Errorf("step %d visitors: GetFunnelStats got %d, want %d (the whole-range query's own answer — NOT the whole day's)",
					i+1, got.Steps[i].Visitors, want.counts[i])
			}
		}
	})

	t.Run("24h rolling window spanning two calendar days", func(t *testing.T) {
		from := day0.Add(5 * time.Hour)
		to := from.Add(24 * time.Hour) // day0 05:00 -> day1 05:00 — not aligned to either midnight

		// Inside the window, one entrant per day.
		insertInternalFunnelPageview(t, c, siteID, "sd24-in-d0", "/", day0.Add(10*time.Hour))
		insertInternalFunnelPageview(t, c, siteID, "sd24-in-d0", "/pricing", day0.Add(10*time.Hour+5*time.Minute))
		insertInternalFunnelPageview(t, c, siteID, "sd24-in-d1", "/", day1.Add(2*time.Hour))
		insertInternalFunnelPageview(t, c, siteID, "sd24-in-d1", "/pricing", day1.Add(2*time.Hour+5*time.Minute))

		// Outside the window on both sides, but on the SAME two calendar days a day-fan-out
		// would scan in full — a whole-day answer would wrongly include both of these too.
		insertInternalFunnelPageview(t, c, siteID, "sd24-out-early", "/", day0.Add(1*time.Hour))
		insertInternalFunnelPageview(t, c, siteID, "sd24-out-early", "/pricing", day0.Add(1*time.Hour+5*time.Minute))
		insertInternalFunnelPageview(t, c, siteID, "sd24-out-late", "/", day1.Add(10*time.Hour))
		insertInternalFunnelPageview(t, c, siteID, "sd24-out-late", "/pricing", day1.Add(10*time.Hour+5*time.Minute))

		want, err := c.getFunnelStatsOptimized(ctx, siteID, steps, from, to, nil)
		if err != nil {
			t.Fatalf("whole-range getFunnelStatsOptimized: %v", err)
		}
		if want.counts[0] != 2 || want.counts[1] != 2 {
			t.Fatalf("fixture self-check: whole-range query over the rolling 24h window should see exactly 2 entrants reaching each step, got %v", want.counts)
		}

		got, err := c.GetFunnelStats(ctx, funnel.ID, siteID, from, to, PageFilters{})
		if err != nil {
			t.Fatalf("GetFunnelStats: %v", err)
		}
		for i := range steps {
			if got.Steps[i].Visitors != want.counts[i] {
				t.Errorf("step %d visitors: GetFunnelStats got %d, want %d (the whole-range query's own answer — NOT the two whole days')",
					i+1, got.Steps[i].Visitors, want.counts[i])
			}
		}
	})
}

// TestFunnelPreviewSubDayRangeMatchesWholeRangeQuery is TestFunnelSubDayRangesBypassTheRollupPath's
// counterpart for PreviewFunnelStats, which — unlike GetFunnelStats/GetAllFunnelStats — had NO
// gate at all before this fix (it fanned out by day unconditionally for "every range the preview
// UI can request"). A period=1h-shaped preview request must answer the narrow window, not the
// containing day.
func TestFunnelPreviewSubDayRangeMatchesWholeRangeQuery(t *testing.T) {
	c := openInternalTestClient(t)
	siteID := seedInternalSite(t, c)
	ensureInternalEventsPartitions(t, c)
	ctx := context.Background()

	steps := []FunnelStep{
		{Order: 0, Name: "Home", Value: "/", Type: "exact"},
		{Order: 1, Name: "Pricing", Value: "/pricing", Type: "exact"},
	}

	day0 := time.Now().UTC().Truncate(24 * time.Hour).Add(-21 * 24 * time.Hour)
	from := day0.Add(19 * time.Hour)
	to := from.Add(1 * time.Hour)

	insertInternalFunnelPageview(t, c, siteID, "pv-sd-in", "/", from.Add(10*time.Minute))
	insertInternalFunnelPageview(t, c, siteID, "pv-sd-in", "/pricing", from.Add(15*time.Minute))
	insertInternalFunnelPageview(t, c, siteID, "pv-sd-out", "/", day0.Add(10*time.Hour))
	insertInternalFunnelPageview(t, c, siteID, "pv-sd-out", "/pricing", day0.Add(10*time.Hour+5*time.Minute))

	want, err := c.getFunnelStatsOptimized(ctx, siteID, steps, from, to, nil)
	if err != nil {
		t.Fatalf("whole-range getFunnelStatsOptimized: %v", err)
	}
	if want.counts[0] != 1 || want.counts[1] != 1 {
		t.Fatalf("fixture self-check: want exactly 1 entrant reaching each step inside the narrow window, got %v", want.counts)
	}

	got, err := c.PreviewFunnelStats(ctx, siteID, steps, from, to)
	if err != nil {
		t.Fatalf("PreviewFunnelStats: %v", err)
	}
	for i := range steps {
		if got.Steps[i].Visitors != want.counts[i] {
			t.Errorf("step %d visitors: PreviewFunnelStats got %d, want %d (the whole-range query's own answer — NOT the whole day's)",
				i+1, got.Steps[i].Visitors, want.counts[i])
		}
	}
}

// TestFunnelWholeDayRangeStillUsesTheRollupPath proves the fix did not over-correct: a genuinely
// day-aligned, unfiltered, CLOSED-day range must still be answered from funnel_daily, exactly as
// before. Plants a WRITER-CONFIRMED rollup row with a count no live computation over the (empty)
// events table could produce — if GetFunnelStats answers with that planted count, the rollup path
// was taken; if it answers 0, it fell back to the live whole-range query and the test catches it.
//
// The second half flips ONE boundary (the end, one hour short of the day) to prove the END check
// is load-bearing too, not just the start: the same planted row must NOT be read once the range is
// no longer exactly a whole day, and GetFunnelStats must fall back to live (0, no real events).
func TestFunnelWholeDayRangeStillUsesTheRollupPath(t *testing.T) {
	c := openInternalTestClient(t)
	siteID := seedInternalSite(t, c)
	ensureInternalEventsPartitions(t, c)
	addFunnelRollupKindColumn(t, c)
	ctx := context.Background()

	steps := []FunnelStep{
		{Order: 0, Name: "Home", Value: "/", Type: "exact"},
		{Order: 1, Name: "Pricing", Value: "/pricing", Type: "exact"},
	}
	funnel, err := c.CreateFunnel(fixtureCtx(ctx), siteID, "whole-day-still-rollup-test", "", steps)
	if err != nil {
		t.Fatalf("create funnel: %v", err)
	}

	today := time.Now().UTC().Truncate(24 * time.Hour)
	dayMinus5 := today.AddDate(0, 0, -5) // closed day, confirmed rows are safe to read

	// NO real events are inserted for dayMinus5 at all — a live computation can only ever answer
	// 0 for it. The planted rollup row's count (777) is therefore unreachable except by reading
	// funnel_daily.
	insertFakeFunnelDailyRow(t, c, siteID, funnel.ID, dayMinus5.Format("2006-01-02"), 1, 777)
	insertFakeFunnelDailyRow(t, c, siteID, funnel.ID, dayMinus5.Format("2006-01-02"), 2, 777)
	markFunnelRollupConfirmed(t, c, siteID, dayMinus5.Format("2006-01-02"))

	t.Run("exact day boundary: reads the rollup", func(t *testing.T) {
		from := dayMinus5
		to := dayMinus5.Add(24*time.Hour - time.Microsecond)

		if !funnelRangeIsRollupEligible(from, to, PageFilters{}) {
			t.Fatalf("fixture self-check: this range must be rollup-eligible")
		}

		got, err := c.GetFunnelStats(ctx, funnel.ID, siteID, from, to, PageFilters{})
		if err != nil {
			t.Fatalf("GetFunnelStats: %v", err)
		}
		if got.Steps[0].Visitors != 777 {
			t.Errorf("step 1 visitors: got %d, want 777 (the confirmed rollup row — only reachable if the rollup path was taken)", got.Steps[0].Visitors)
		}
		if got.Steps[1].Visitors != 777 {
			t.Errorf("step 2 visitors: got %d, want 777 (the confirmed rollup row — only reachable if the rollup path was taken)", got.Steps[1].Visitors)
		}
	})

	t.Run("end one hour short of the day boundary: falls back to live", func(t *testing.T) {
		from := dayMinus5
		to := dayMinus5.Add(23 * time.Hour) // NOT a day boundary — ineligible by the END check

		if funnelRangeIsRollupEligible(from, to, PageFilters{}) {
			t.Fatalf("fixture self-check: this range must NOT be rollup-eligible")
		}

		got, err := c.GetFunnelStats(ctx, funnel.ID, siteID, from, to, PageFilters{})
		if err != nil {
			t.Fatalf("GetFunnelStats: %v", err)
		}
		if got.Steps[0].Visitors != 0 {
			t.Errorf("step 1 visitors: got %d, want 0 (live, over an events table with no rows for this day — the planted rollup row must NOT be read once the range is not day-aligned)", got.Steps[0].Visitors)
		}
	})
}

// An event condition alone is a filter: funnel_daily is built unfiltered, so a funnel read under a condition never
// reads it, whatever the range (design 15-11-2026-event-and-outbound-link-filter-design.md §6.3).
func TestFunnelRollupRefusesAnEventCondition(t *testing.T) {
	loc := time.UTC
	from := time.Date(2026, 10, 1, 0, 0, 0, 0, loc)
	to := from.AddDate(0, 0, 7).Add(-time.Microsecond)
	if !funnelRangeIsRollupEligible(from, to, PageFilters{}) {
		t.Fatal("control: an unfiltered closed week is not rollup-eligible")
	}
	pf := PageFilters{Events: []EventCondition{{Match: EventMatchIs, Events: []string{"signup"}}}}
	if funnelRangeIsRollupEligible(from, to, pf) {
		t.Error("a funnel under an event condition reads the unfiltered rollup")
	}
}
