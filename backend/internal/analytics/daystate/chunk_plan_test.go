package daystate

import (
	"sort"
	"testing"
	"time"
)

func tbilisiDay(t *testing.T, d int) time.Time {
	t.Helper()
	loc, err := time.LoadLocation("Asia/Tbilisi")
	if err != nil {
		t.Fatal(err)
	}
	return time.Date(2026, 10, d, 0, 0, 0, 0, loc)
}

// spanRows is what a chunk's build actually scans: every candidate day from the chunk's first day to
// its last (BuildChunk reads the whole span), plus spanHas reporting a day inside the span that is not
// a candidate at all (fresh), whose rows the estimate never counted.
func spanRows(c Chunk, est map[string]uint64) (rows uint64, uncounted bool) {
	first, last := c.Days[0], c.Days[len(c.Days)-1]
	for d := first; !d.After(last); d = time.Date(d.Year(), d.Month(), d.Day()+1, 0, 0, 0, 0, d.Location()) {
		n, ok := est[d.Format("2006-01-02")]
		if !ok {
			uncounted = true
		}
		rows += n
	}
	return rows, uncounted
}

// TestPlanChunksNeverSpansMoreThanItEstimated: a chunk's build scans its whole span, so every chunk
// must be calendar-consecutive candidate days whose sum is within the budget (or one day alone).
// The 14-10-2026 case: the busiest site's 03-06 October, all stale, 425-490 k rows each, 1 M budget.
// Largest-first packing made {05, 04} and {03, 06}, and {03, 06} scanned all four days (~1.85 M rows)
// and failed with code 241 every pass.
//
// Mutation: restore the largest-first packing (sort by RowEstimate descending, no isNextDay check)
// and the 03-06 case fails on a span of 1.85 M rows.
func TestPlanChunksNeverSpansMoreThanItEstimated(t *testing.T) {
	const budget = 1_000_000
	cases := []struct {
		name string
		est  map[int]uint64
	}{
		{"the busiest site's 03-06 October", map[int]uint64{3: 429_872, 4: 486_068, 5: 490_550, 6: 425_020}},
		{"a fresh day between two small stale days", map[int]uint64{3: 10_000, 5: 10_000}},
		{"a run of small days packs up to the budget", map[int]uint64{1: 300_000, 2: 300_000, 3: 300_000, 4: 300_000, 5: 300_000}},
		{"a day over the budget stays alone", map[int]uint64{7: 1_500_000, 8: 100_000, 9: 100_000}},
		{"mixed sizes with gaps", map[int]uint64{1: 900_000, 2: 50_000, 3: 50_000, 6: 400_000, 7: 700_000, 9: 1_000, 10: 1_000}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			est := map[string]uint64{} // keyed by date: time.Time keys compare the *Location pointer
			var cands []DayCandidate
			for d, n := range tc.est {
				day := tbilisiDay(t, d)
				est[day.Format("2006-01-02")] = n
				cands = append(cands, DayCandidate{Day: day, RowEstimate: n})
			}
			chunks := PlanChunks(cands, budget)

			var seen []time.Time
			for _, c := range chunks {
				if len(c.Days) == 0 {
					t.Fatal("empty chunk")
				}
				seen = append(seen, c.Days...)
				rows, uncounted := spanRows(c, est)
				if uncounted {
					t.Errorf("chunk %v spans a day that is not a candidate: its rows were never estimated", c.Days)
				}
				if len(c.Days) > 1 && rows > budget {
					t.Errorf("chunk %v scans a span of %d rows, over the %d budget", c.Days, rows, budget)
				}
			}
			if len(seen) != len(cands) {
				t.Fatalf("%d days planned, want %d (no day dropped or duplicated)", len(seen), len(cands))
			}
			sort.Slice(seen, func(i, j int) bool { return seen[i].Before(seen[j]) })
			for i := 1; i < len(seen); i++ {
				if seen[i].Equal(seen[i-1]) {
					t.Fatalf("day %v planned twice", seen[i])
				}
			}
		})
	}
}

// TestPlanChunksPacksConsecutiveSmallDays: packing still happens where it is safe, so a small site's
// backfill does not become one statement per day.
func TestPlanChunksPacksConsecutiveSmallDays(t *testing.T) {
	var cands []DayCandidate
	for d := 1; d <= 10; d++ {
		cands = append(cands, DayCandidate{Day: tbilisiDay(t, d), RowEstimate: 50_000})
	}
	chunks := PlanChunks(cands, 1_000_000)
	if len(chunks) != 1 || len(chunks[0].Days) != 10 {
		t.Fatalf("10 consecutive 50 k-row days planned as %d chunks, want 1 chunk of 10", len(chunks))
	}
}

// TestIsNextDayAcrossDST: a 25-hour (DST fall-back) day is still one calendar day.
func TestIsNextDayAcrossDST(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatal(err)
	}
	a := time.Date(2026, 10, 25, 0, 0, 0, 0, loc) // the 25-hour day
	b := time.Date(2026, 10, 26, 0, 0, 0, 0, loc)
	if !isNextDay(a, b) {
		t.Fatal("26-10 is not the day after 25-10 across the DST change")
	}
	if isNextDay(a, time.Date(2026, 10, 27, 0, 0, 0, 0, loc)) {
		t.Fatal("27-10 read as the day after 25-10")
	}
}
