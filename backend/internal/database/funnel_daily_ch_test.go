package database_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// TestFunnelDailyCHDiffWritesOnlyWhatChangedAndPrunes pins FunnelDailyCHDiff to the Postgres
// writer's two halves: the guarded upsert (an unchanged step — reach and both sample arrays equal,
// an empty array equal to none — is not written; a changed reach, a changed sample, a reordered
// sample list and a new step are) and the prune (a step past a processed funnel's count is
// tombstoned). A funnel the writer did not process is left alone, as Postgres leaves it.
//
// MUTATION CHECKS: drop the equality guard → the unchanged steps are written; drop the tombstone
// loop → step 3 of "a" is not tombstoned; tombstone unprocessed funnels too → "untouched" is.
func TestFunnelDailyCHDiffWritesOnlyWhatChangedAndPrunes(t *testing.T) {
	step := func(f string, n int, reached int64, prev, entry []float64) database.FunnelDailyCHStep {
		return database.FunnelDailyCHStep{FunnelID: f, StepNo: n, Reached: reached, FromPrev: prev, FromEntry: entry}
	}
	current := []database.FunnelDailyCHStep{
		step("a", 1, 10, []float64{}, nil), // nil and empty are the same array
		step("a", 2, 4, []float64{1, 2}, []float64{1, 2}),
		step("a", 3, 1, []float64{5}, []float64{7}), // the funnel lost this step
		step("b", 1, 3, nil, nil),
		step("b", 2, 2, []float64{1, 2}, []float64{3, 4}),
		step("untouched", 1, 9, nil, nil),
		step("untouched", 4, 9, nil, nil),
	}
	next := []database.FunnelDailyCHFunnelDay{
		{FunnelID: "a", Steps: []database.FunnelDailyCHStep{
			step("a", 1, 10, nil, []float64{}),                  // unchanged
			step("a", 2, 4, []float64{1, 2}, []float64{1, 2.5}), // one sample changed
		}},
		{FunnelID: "b", Steps: []database.FunnelDailyCHStep{
			step("b", 1, 4, nil, nil),                         // reach changed
			step("b", 2, 2, []float64{2, 1}, []float64{3, 4}), // same samples, other order: IS DISTINCT FROM
			step("b", 3, 0, []float64{}, []float64{}),         // new step
		}},
	}
	up, tomb := database.FunnelDailyCHDiff(current, next)
	var gotUp []string
	for _, r := range up {
		gotUp = append(gotUp, r.FunnelID+"/"+string(rune('0'+r.StepNo)))
	}
	if want := []string{"a/2", "b/1", "b/2", "b/3"}; !reflect.DeepEqual(gotUp, want) {
		t.Fatalf("upserts %v, want %v", gotUp, want)
	}
	if want := []database.FunnelDailyCHKey{{FunnelID: "a", StepNo: 3}}; !reflect.DeepEqual(tomb, want) {
		t.Fatalf("tombstones %v, want %v", tomb, want)
	}

	up, tomb = database.FunnelDailyCHDiff(nil, nil)
	if len(up)+len(tomb) != 0 {
		t.Fatalf("an empty day wrote %v %v", up, tomb)
	}
}

// TestFunnelDailyCHVersionOutranksEveryPhysicalRow: a write's version is its read start in
// microseconds, raised above the day's highest physical version when that is not already lower —
// the case of a writer whose transaction began before the previous holder of the day's lock.
//
// MUTATION CHECK: return the read start alone → the second case writes at a version the previous
// write already holds, and FINAL keeps the older data.
func TestFunnelDailyCHVersionOutranksEveryPhysicalRow(t *testing.T) {
	rs := time.Date(2026, 10, 10, 20, 0, 0, 0, time.UTC)
	us := uint64(rs.UnixMicro())
	for _, tc := range []struct {
		max, want uint64
	}{
		{0, us},
		{us - 1, us},
		{us, us + 1},
		{us + 5_000_000, us + 5_000_001},
	} {
		if got := database.FunnelDailyCHVersion(rs, tc.max); got != tc.want {
			t.Fatalf("FunnelDailyCHVersion(rs, %d) = %d, want %d", tc.max, got, tc.want)
		}
	}
	if got := database.FunnelDailyCHVersion(time.Time{}, 7); got != 8 {
		t.Fatalf("a zero read start: %d, want 8", got)
	}
}
