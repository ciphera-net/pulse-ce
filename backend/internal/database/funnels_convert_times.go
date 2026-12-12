package database

import (
	"math"
	"sort"
)

// * ConvertTimes is how long a funnel's completions took: every completion's seconds from its first step to its last,
// * binned for the Funnels page's Time to convert view (R156, "How long it took"). Twelve bins evenly spaced on a log
// * scale between the 2nd and the 98th percentile, the tails folded into the end bins, so a funnel where a few take
// * days still draws. P50 equals MedianConvertSeconds (the same PERCENTILE_CONT interpolation); P90 is the view's
// * "nine in ten". Built from the same merged samples as the median, so it never disagrees with the funnel's numbers.
type ConvertTimes struct {
	Count  int       `json:"count"`
	P50    float64   `json:"p50_seconds"`
	P90    float64   `json:"p90_seconds"`
	Edges  []float64 `json:"edges_seconds"` // convertTimeBins+1 edges, ascending
	Counts []int     `json:"counts"`        // convertTimeBins counts; they sum to Count
}

const convertTimeBins = 12

// * percentileContSorted is PERCENTILE_CONT(q) over an ascending, non-empty slice: linear interpolation between the
// * closest ranks (medianContInterp's algorithm at any q).
func percentileContSorted(sorted []float64, q float64) float64 {
	pos := q * float64(len(sorted)-1)
	lo, hi := int(math.Floor(pos)), int(math.Ceil(pos))
	return sorted[lo] + (sorted[hi]-sorted[lo])*(pos-float64(lo))
}

// * convertTimesOf bins the samples; nil under two completions (no distribution to draw). The low edge is at least
// * one second, so the log scale is defined when a completion takes no measurable time; a set whose 2nd and 98th
// * percentiles meet gets a high edge of twice the low one.
func convertTimesOf(samples []float64) *ConvertTimes {
	if len(samples) < 2 {
		return nil
	}
	s := append([]float64(nil), samples...)
	sort.Float64s(s)
	lo := math.Max(1, percentileContSorted(s, 0.02))
	hi := percentileContSorted(s, 0.98)
	if hi <= lo {
		hi = lo * 2
	}
	n := convertTimeBins
	edges := make([]float64, n+1)
	for i := range edges {
		edges[i] = lo * math.Pow(hi/lo, float64(i)/float64(n))
	}
	counts := make([]int, n)
	for _, t := range s {
		switch {
		case t < edges[1]:
			counts[0]++
		case t >= edges[n-1]:
			counts[n-1]++
		default:
			// * edges[j] <= t < edges[j+1], j in 1..n-2: the first bin whose upper edge is above t.
			counts[sort.Search(n, func(k int) bool { return edges[k+1] > t })]++
		}
	}
	return &ConvertTimes{Count: len(s), P50: percentileContSorted(s, 0.5), P90: percentileContSorted(s, 0.9), Edges: edges, Counts: counts}
}
