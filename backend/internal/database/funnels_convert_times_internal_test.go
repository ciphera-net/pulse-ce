package database

import (
	"math"
	"testing"
)

// The Funnels page's Time to convert view (R156, "How long it took") draws convert_times. What this pins:
//   - the bins match the reviewed design's own algorithm (the lab's record-r4.py hist(): twelve bins evenly spaced on a
//     log scale between the 2nd and the 98th percentile, the tails folded into the end bins), pinned by its output on
//     a fixed set;
//   - P50 is the funnel's MedianConvertSeconds (the same PERCENTILE_CONT), and the counts sum to every completion;
//   - nothing under two completions; a set of equal times still draws (the high edge doubles the low one);
//   - the day-shaped read keeps the last step's samples, which GetFunnelStats bins.

var convertRef = []float64{0, 5, 12, 30, 31, 45, 60, 61, 90, 120, 180, 240, 300, 600, 900, 1800, 3600, 7200, 86400, 2, 75, 150, 200, 410, 95}

func TestConvertTimesOfMatchesTheDesignAlgorithm(t *testing.T) {
	ct := convertTimesOf(convertRef)
	if ct == nil {
		t.Fatal("convertTimesOf: nil for 25 completions")
	}
	// record-r4.py hist() on the same 25 times (run 02-12-2026): counts and edges.
	wantCounts := []int{2, 1, 1, 2, 4, 6, 3, 2, 1, 2, 0, 1}
	wantEdges := []float64{1.0, 2.456925, 6.036478, 14.831171, 36.439068, 89.528039, 219.963633, 540.434044, 1327.805652, 3262.318261, 8015.269719, 19692.912687, 48384.0}
	if len(ct.Counts) != convertTimeBins || len(ct.Edges) != convertTimeBins+1 {
		t.Fatalf("bins: %d counts, %d edges", len(ct.Counts), len(ct.Edges))
	}
	for i := range wantCounts {
		if ct.Counts[i] != wantCounts[i] {
			t.Fatalf("counts = %v, want %v", ct.Counts, wantCounts)
		}
	}
	for i := range wantEdges {
		if math.Abs(ct.Edges[i]-wantEdges[i]) > 1e-5 {
			t.Fatalf("edge %d = %v, want %v", i, ct.Edges[i], wantEdges[i])
		}
	}
	if ct.Count != 25 || ct.P50 != 120 || math.Abs(ct.P90-2880) > 1e-6 {
		t.Fatalf("count %d, p50 %v, p90 %v; want 25, 120, 2880", ct.Count, ct.P50, ct.P90)
	}
}

func TestConvertTimesOfAgreesWithTheMedianAndCountsEveryCompletion(t *testing.T) {
	ct := convertTimesOf(convertRef)
	med := medianContInterp(convertRef)
	if med == nil || ct.P50 != *med {
		t.Fatalf("p50 %v, MedianConvertSeconds %v", ct.P50, med)
	}
	sum := 0
	for _, c := range ct.Counts {
		sum += c
	}
	if sum != len(convertRef) {
		t.Fatalf("counts sum to %d, want %d", sum, len(convertRef))
	}
	for i := 1; i < len(ct.Edges); i++ {
		if ct.Edges[i] <= ct.Edges[i-1] {
			t.Fatalf("edges not ascending: %v", ct.Edges)
		}
	}
	// The caller's slice is not reordered (the median and the read share it).
	if convertRef[0] != 0 || convertRef[19] != 2 {
		t.Fatal("convertTimesOf sorted the caller's samples in place")
	}
}

func TestConvertTimesOfEdgeCases(t *testing.T) {
	if convertTimesOf(nil) != nil || convertTimesOf([]float64{42}) != nil {
		t.Fatal("under two completions there is no distribution")
	}
	same := convertTimesOf([]float64{30, 30, 30, 30})
	if same == nil || same.Edges[0] != 30 || same.Edges[convertTimeBins] != 60 || same.Counts[0] != 4 {
		t.Fatalf("equal times: %+v", same)
	}
	// A completion that took no measurable time sits in the first bin; one far past the 98th percentile in the last.
	tails := convertTimesOf([]float64{0, 10, 20, 30, 40, 50, 60, 70, 80, 90, 1e7})
	if tails.Counts[0] < 1 || tails.Counts[convertTimeBins-1] < 1 {
		t.Fatalf("tails not folded into the end bins: %v", tails.Counts)
	}
}

func TestFunnelStatsResultFromDayKeepsTheLastStepsSamples(t *testing.T) {
	d := &funnelDayStats{
		reached:        []int{3, 2},
		fromPrevTimes:  [][]float64{nil, {5, 9}},
		fromEntryTimes: [][]float64{nil, {5, 9}},
	}
	r := funnelStatsResultFromDay(d, 2)
	if len(r.convertSamples) != 2 || r.convertSamples[0] != 5 || r.convertSamples[1] != 9 {
		t.Fatalf("convertSamples = %v, want the last step's from-entry samples", r.convertSamples)
	}
	if ct := convertTimesOf(r.convertSamples); ct == nil || ct.Count != 2 {
		t.Fatalf("convert times from the day result: %+v", ct)
	}
}
