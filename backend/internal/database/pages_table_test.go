package database

import (
	"strings"
	"testing"
	"time"
)

// 🔴 The shared SQL constants carry an UNCHECKED contract about their input CTE:
// VisitNumberExpr (via VisitMarksCTE) reads `prev_ts`, and PageTimeExpr reads
// `next_ts`. Nothing in the type system says so. The first draft of this query
// selected only next_ts — it compiled, vetted and built clean, and would have
// failed at the database with `column prev_ts does not exist`. It was caught by
// dumping the generated SQL, which is not a thing that happens by default.
func TestPagesTableQuerySelectsBothWindowColumns(t *testing.T) {
	q := pagesTableQueryFor("")
	for _, want := range []string{
		"LAG(timestamp)",
		"as prev_ts",
		"LEAD(timestamp)",
		"as next_ts",
	} {
		if !strings.Contains(q, want) {
			t.Fatalf("pages query is missing %q — the shared visit/duration constants read it,\n"+
				"and omitting it fails only at the database. Query:\n%s", want, q)
		}
	}
}

// * The duration rule must be COMPOSED from PageTimeExpr, never restated. One
// * definition per metric (F16): the 04-09 visit-duration rebuild is what happens
// * when two places spell the same rule and drift.
func TestPagesTableQueryComposesSharedDurationDefinition(t *testing.T) {
	q := pagesTableQueryFor("")
	if !strings.Contains(q, PageTimeExpr) {
		t.Fatal("pages query does not contain PageTimeExpr verbatim — it must compose the " +
			"shared constant, not restate the duration rule")
	}
	if !strings.Contains(q, "AVG(page_time)") {
		t.Fatal("time on page must be AVG over the per-pageview expression; averaging a " +
			"visit-level duration is the visit-vs-page scoping defect this file exists to avoid")
	}
	// The visit-scoped rate must NOT appear: that is dimension_rates' job, and
	// rendering it under a per-page header is the false label in §4 of the design.
	if strings.Contains(q, "AVG(s.duration)") {
		t.Fatal("pages query must not average whole-visit duration")
	}
}

// * Bounce here is ENTRY-scoped — of the visits that ENTERED on this page, the
// * share that were one pageview. The dimension-rates form (any visit that
// * touched the page) answers a different question under the same word.
func TestPagesTableQueryUsesEntryScopedBounce(t *testing.T) {
	q := pagesTableQueryFor("")
	if !strings.Contains(q, "FILTER (WHERE seq_in_visit = 1 AND visit_len = 1)") {
		t.Fatal("entry bounce numerator must be visits entering here whose whole visit was one page")
	}
	if !strings.Contains(q, "NULLIF(COUNT(*) FILTER (WHERE seq_in_visit = 1), 0)") {
		t.Fatal("entry bounce denominator must be ENTRIES, not pageviews — and must be NULLIF'd " +
			"so a page nobody entered reports NULL rather than 0%")
	}
}

// * Entries and exits are VISIT-scoped. A session can hold several visits, and
// * the second visit's first page is an entry — a session-scoped test would
// * undercount and disagree with GetEntryPages/GetExitPages.
func TestPagesTableQueryScopesEntriesAndExitsToVisits(t *testing.T) {
	q := pagesTableQueryFor("")
	if !strings.Contains(q, "PARTITION BY session_id, visit_no ORDER BY timestamp, id) as seq_in_visit") {
		t.Fatal("seq_in_visit must be numbered within the VISIT, not the session")
	}
	if !strings.Contains(q, "FILTER (WHERE seq_in_visit = visit_len)") {
		t.Fatal("an exit is the last page OF THE VISIT; `next_ts IS NULL` would be session-scoped")
	}
}

// * The filter clause must reach the base predicate, or a filtered Pages tab
// * silently shows the unfiltered population.
func TestPagesTableQueryAppliesFilterClause(t *testing.T) {
	q := pagesTableQueryFor(" AND country = $5")
	if !strings.Contains(q, "AND country = $5") {
		t.Fatal("filter clause did not reach the query")
	}
	if strings.Count(q, "AND country = $5") != 1 {
		t.Fatal("filter clause must be applied exactly once, in ordered_events")
	}
}

func day(y int, m time.Month, d int) time.Time {
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// 🔴 The NULL rules are the part that is easy to get quietly wrong, so they are
// tested directly. A delta of 0 claims a page was FLAT; nil says it could not be
// compared. Those are different facts and a customer reads them differently.
func TestAssemblePageTrendsNullRules(t *testing.T) {
	start := day(2026, 9, 15)
	days := 3 // 15, 16, 17 — previous window is 12, 13, 14

	rows := []*PageTableRow{
		{Path: "/grew"},
		{Path: "/shrank"},
		{Path: "/brand-new"},  // nothing in the prior window
		{Path: "/prior-zero"}, // prior window present but summing to zero
		{Path: "/absent"},     // no rollup rows at all
	}
	recs := []pageDailyRecord{
		{Path: "/grew", Day: day(2026, 9, 13), Pageviews: 10},
		{Path: "/grew", Day: day(2026, 9, 15), Pageviews: 12},
		{Path: "/grew", Day: day(2026, 9, 17), Pageviews: 8},

		{Path: "/shrank", Day: day(2026, 9, 12), Pageviews: 40},
		{Path: "/shrank", Day: day(2026, 9, 16), Pageviews: 10},

		{Path: "/brand-new", Day: day(2026, 9, 16), Pageviews: 5},

		{Path: "/prior-zero", Day: day(2026, 9, 13), Pageviews: 0},
		{Path: "/prior-zero", Day: day(2026, 9, 15), Pageviews: 7},

		// a path nobody asked for must not create a row
		{Path: "/not-in-the-table", Day: day(2026, 9, 16), Pageviews: 99},
	}

	assemblePageTrends(rows, recs, start, days)
	by := map[string]*PageTableRow{}
	for _, r := range rows {
		by[r.Path] = r
	}

	// 20 in the range against 10 before it
	if got := by["/grew"].Delta; got == nil || *got != 100 {
		t.Fatalf("/grew delta = %v, want +100", got)
	}
	if want := []int64{12, 0, 8}; !equalInt64(by["/grew"].Trend, want) {
		t.Fatalf("/grew trend = %v, want %v — a day with no row is a 0 in the series, "+
			"which is correct for a sparkline and is NOT the same as a nil delta", by["/grew"].Trend, want)
	}

	if got := by["/shrank"].Delta; got == nil || *got != -75 {
		t.Fatalf("/shrank delta = %v, want -75", got)
	}

	if by["/brand-new"].Delta != nil {
		t.Fatal("/brand-new has no prior window: delta must be nil, not 0 — the page did not " +
			"exist last period, which is not the same as being flat")
	}
	if want := []int64{0, 5, 0}; !equalInt64(by["/brand-new"].Trend, want) {
		t.Fatalf("/brand-new trend = %v, want %v", by["/brand-new"].Trend, want)
	}

	if by["/prior-zero"].Delta != nil {
		t.Fatal("/prior-zero's previous window sums to zero: delta must be nil, not a " +
			"division by zero and not 0%")
	}

	if by["/absent"].Delta != nil || len(by["/absent"].Trend) != 0 {
		t.Fatalf("/absent has no rollup rows at all: trend empty and delta nil, got %v / %v",
			by["/absent"].Trend, by["/absent"].Delta)
	}
}

// * A rollup row outside the requested window must not land in the series.
func TestAssemblePageTrendsIgnoresDaysBeyondTheRange(t *testing.T) {
	start := day(2026, 9, 15)
	rows := []*PageTableRow{{Path: "/p"}}
	assemblePageTrends(rows, []pageDailyRecord{
		{Path: "/p", Day: day(2026, 9, 15), Pageviews: 3},
		{Path: "/p", Day: day(2026, 9, 99), Pageviews: 7}, // normalises well past the end
	}, start, 2)
	if want := []int64{3, 0}; !equalInt64(rows[0].Trend, want) {
		t.Fatalf("trend = %v, want %v — a day past the range must be dropped, not folded "+
			"into the last bucket", rows[0].Trend, want)
	}
}

func equalInt64(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
