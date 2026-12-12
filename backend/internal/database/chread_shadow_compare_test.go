package database

import (
	"context"
	"errors"
	"testing"
	"time"
)

// ─── ShadowDiff ─────────────────────────────────────────────────────────────────────────────────

func TestShadowDiff_EqualScalarsAndStrings(t *testing.T) {
	if diffs := ShadowDiff(7, 7); len(diffs) != 0 {
		t.Errorf("ShadowDiff(7, 7) = %+v, want none", diffs)
	}
	if diffs := ShadowDiff("a", "a"); len(diffs) != 0 {
		t.Errorf("ShadowDiff(\"a\", \"a\") = %+v, want none", diffs)
	}
}

func TestShadowDiff_DifferingBareLeafGetsDotPath(t *testing.T) {
	diffs := ShadowDiff("ch", "pg")
	if len(diffs) != 1 || diffs[0].Path != "." {
		t.Fatalf("ShadowDiff(\"ch\", \"pg\") = %+v, want one diff at path \".\"", diffs)
	}
}

func TestShadowDiff_DifferingIntIsNumericWithBothValues(t *testing.T) {
	type s struct{ N int }
	diffs := ShadowDiff(s{N: 5}, s{N: 3})
	if len(diffs) != 1 {
		t.Fatalf("diffs = %+v, want exactly 1", diffs)
	}
	d := diffs[0]
	if d.Path != "N" || !d.Numeric || d.GotNumeric != 5 || d.WantNumeric != 3 {
		t.Errorf("diff = %+v, want {Path: N, Numeric: true, GotNumeric: 5, WantNumeric: 3}", d)
	}
}

func TestShadowDiff_StructFieldPathsNest(t *testing.T) {
	type inner struct{ Pageviews int }
	type outer struct{ Stats inner }
	diffs := ShadowDiff(outer{Stats: inner{Pageviews: 1}}, outer{Stats: inner{Pageviews: 2}})
	if len(diffs) != 1 || diffs[0].Path != "Stats.Pageviews" {
		t.Fatalf("diffs = %+v, want one diff at \"Stats.Pageviews\"", diffs)
	}
}

func TestShadowDiff_UnexportedFieldsAreInvisible(t *testing.T) {
	type s struct{ n int }
	// shadowDiffValue's own struct walk skips f.PkgPath != "" before ever touching the field's
	// Value — reading an unexported field via reflect's own Interface() panics for a type
	// obtained from outside its package, so skipping first is what keeps this safe on an
	// arbitrary caller's result type. The two values below differ (1 vs 2) but must produce NO
	// diff, since the differing field is never visited at all.
	if diffs := ShadowDiff(s{n: 1}, s{n: 2}); len(diffs) != 0 {
		t.Errorf("diffs = %+v, want none (unexported field must never be visited)", diffs)
	}
}

func TestShadowDiff_ProvenanceFieldIsSkippedEntirely(t *testing.T) {
	type s struct {
		Pageviews int
		Snapshot  string `shadow:"ignore"`
	}
	diffs := ShadowDiff(s{Pageviews: 1, Snapshot: "ch"}, s{Pageviews: 1, Snapshot: "pg"})
	if len(diffs) != 0 {
		t.Errorf("diffs = %+v, want none (Snapshot is tagged shadow:\"ignore\")", diffs)
	}
}

func TestShadowDiff_PointerNilnessIsDistinctFromValueDiff(t *testing.T) {
	type s struct{ N *int }
	zero := 0
	nilVsZero := ShadowDiff(s{N: nil}, s{N: &zero})
	if len(nilVsZero) != 1 || nilVsZero[0].Path != "N.nilness" {
		t.Fatalf("nil vs pointer-to-zero: diffs = %+v, want one \"N.nilness\" diff — this IS the NULL vs 0 case", nilVsZero)
	}

	five, alsoFive := 5, 5
	bothNonNilEqual := ShadowDiff(s{N: &five}, s{N: &alsoFive})
	if len(bothNonNilEqual) != 0 {
		t.Errorf("two non-nil pointers to equal values: diffs = %+v, want none", bothNonNilEqual)
	}

	bothNil := ShadowDiff(s{N: nil}, s{N: nil})
	if len(bothNil) != 0 {
		t.Errorf("two nil pointers: diffs = %+v, want none", bothNil)
	}

	three := 3
	bothNonNilDiffer := ShadowDiff(s{N: &five}, s{N: &three})
	if len(bothNonNilDiffer) != 1 || !bothNonNilDiffer[0].Numeric {
		t.Errorf("two non-nil pointers to different values: diffs = %+v, want one numeric diff (not nilness)", bothNonNilDiffer)
	}
}

func TestShadowDiff_SliceLengthAndOrderSensitivity(t *testing.T) {
	type s struct{ Pages []string }

	lenDiff := ShadowDiff(s{Pages: []string{"a"}}, s{Pages: []string{"a", "b"}})
	if len(lenDiff) != 1 || lenDiff[0].Path != "Pages.len" || !lenDiff[0].Numeric {
		t.Fatalf("length diff = %+v, want one numeric \"Pages.len\" diff", lenDiff)
	}
	if lenDiff[0].GotNumeric != 1 || lenDiff[0].WantNumeric != 2 {
		t.Errorf("length diff values = %+v, want got=1 want=2", lenDiff[0])
	}

	// Same SET, different ORDER — a rank/tie-break divergence — must be reported: ShadowDiff is
	// order-sensitive by construction (this file's own ShadowDiff doc comment).
	orderDiff := ShadowDiff(s{Pages: []string{"a", "b"}}, s{Pages: []string{"b", "a"}})
	if len(orderDiff) != 2 {
		t.Fatalf("reordered slice: diffs = %+v, want 2 (both positions differ)", orderDiff)
	}
	for i, d := range orderDiff {
		want := "Pages[" + string(rune('0'+i)) + "]"
		if d.Path != want {
			t.Errorf("diff[%d].Path = %q, want %q", i, d.Path, want)
		}
	}

	equalOrder := ShadowDiff(s{Pages: []string{"a", "b"}}, s{Pages: []string{"a", "b"}})
	if len(equalOrder) != 0 {
		t.Errorf("identical slices: diffs = %+v, want none", equalOrder)
	}
}

func TestShadowDiff_NilSliceVsEmptySliceIsNilness(t *testing.T) {
	type s struct{ Pages []string }
	diffs := ShadowDiff(s{Pages: nil}, s{Pages: []string{}})
	if len(diffs) != 1 || diffs[0].Path != "Pages.nilness" {
		t.Fatalf("nil vs empty slice: diffs = %+v, want one \"Pages.nilness\" diff", diffs)
	}
}

func TestShadowDiff_MapKeyPresenceAndValueDiffs(t *testing.T) {
	type s struct{ M map[string]int }

	missingOnWant := ShadowDiff(s{M: map[string]int{"a": 1, "b": 2}}, s{M: map[string]int{"a": 1}})
	if len(missingOnWant) != 1 || missingOnWant[0].Path != "M[b].nilness" {
		t.Fatalf("key present only on got: diffs = %+v, want one \"M[b].nilness\" diff", missingOnWant)
	}

	missingOnGot := ShadowDiff(s{M: map[string]int{"a": 1}}, s{M: map[string]int{"a": 1, "b": 2}})
	if len(missingOnGot) != 1 || missingOnGot[0].Path != "M[b].nilness" {
		t.Fatalf("key present only on want: diffs = %+v, want one \"M[b].nilness\" diff", missingOnGot)
	}

	valueDiff := ShadowDiff(s{M: map[string]int{"a": 1}}, s{M: map[string]int{"a": 2}})
	if len(valueDiff) != 1 || valueDiff[0].Path != "M[a]" || !valueDiff[0].Numeric {
		t.Fatalf("value diff = %+v, want one numeric \"M[a]\" diff", valueDiff)
	}

	equal := ShadowDiff(s{M: map[string]int{"a": 1, "b": 2}}, s{M: map[string]int{"b": 2, "a": 1}})
	if len(equal) != 0 {
		t.Errorf("equal maps (different iteration order, irrelevant for a map): diffs = %+v, want none", equal)
	}
}

func TestShadowDiff_FloatToleranceMatchesP224vFloatsClose(t *testing.T) {
	type s struct{ Avg float64 }

	// Within 1e-9 relative: no diff (the measured real-scale case from
	// today_single_pass_pulse224_verification_test.go's own doc comment, 1.8e-13 relative).
	within := ShadowDiff(s{Avg: 54.51801572234653}, s{Avg: 54.518015722346526})
	if len(within) != 0 {
		t.Errorf("1.8e-13 relative diff: diffs = %+v, want none (within 1e-9 tolerance)", within)
	}

	// Comfortably outside 1e-9 relative: a real diff.
	outside := ShadowDiff(s{Avg: 100.0}, s{Avg: 100.01})
	if len(outside) != 1 || !outside[0].Numeric {
		t.Fatalf("0.01 relative diff: diffs = %+v, want one numeric diff", outside)
	}

	// want == 0 demands got be EXACTLY 0 — p224vFloatsClose's own zero-denominator rule.
	zeroWantNonZeroGot := ShadowDiff(s{Avg: 0.0000001}, s{Avg: 0})
	if len(zeroWantNonZeroGot) != 1 {
		t.Errorf("non-zero got vs zero want: diffs = %+v, want one diff (no relative tolerance against a zero denominator)", zeroWantNonZeroGot)
	}
	zeroBoth := ShadowDiff(s{Avg: 0}, s{Avg: 0})
	if len(zeroBoth) != 0 {
		t.Errorf("zero vs zero: diffs = %+v, want none", zeroBoth)
	}
}

func TestShadowDiff_TimeComparesByEqualNotByField(t *testing.T) {
	type s struct{ At time.Time }
	utc := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	sameInstantDifferentLocation := utc.In(time.FixedZone("x", 3600))
	diffs := ShadowDiff(s{At: utc}, s{At: sameInstantDifferentLocation})
	if len(diffs) != 0 {
		t.Errorf("same instant, different *time.Location representation: diffs = %+v, want none (time.Time compares via Equal)", diffs)
	}

	later := utc.Add(time.Second)
	realDiff := ShadowDiff(s{At: utc}, s{At: later})
	if len(realDiff) != 1 {
		t.Errorf("genuinely different instants: diffs = %+v, want one diff", realDiff)
	}
}

func TestShadowDiff_BoolLeaf(t *testing.T) {
	type s struct{ Live bool }
	if diffs := ShadowDiff(s{Live: true}, s{Live: false}); len(diffs) != 1 {
		t.Errorf("diffs = %+v, want one diff", diffs)
	}
	if diffs := ShadowDiff(s{Live: true}, s{Live: true}); len(diffs) != 0 {
		t.Errorf("diffs = %+v, want none", diffs)
	}
}

func TestShadowDiff_NestedStructWithinSliceWithinStruct(t *testing.T) {
	type row struct {
		Path      string
		Pageviews int
	}
	type dash struct{ TopPages []row }

	got := dash{TopPages: []row{{Path: "/a", Pageviews: 5}, {Path: "/b", Pageviews: 3}}}
	want := dash{TopPages: []row{{Path: "/a", Pageviews: 5}, {Path: "/b", Pageviews: 4}}}
	diffs := ShadowDiff(got, want)
	if len(diffs) != 1 || diffs[0].Path != "TopPages[1].Pageviews" {
		t.Fatalf("diffs = %+v, want one diff at \"TopPages[1].Pageviews\"", diffs)
	}
}

// ─── ClassifyShadowDiff ─────────────────────────────────────────────────────────────────────────

// shadowSnap is a minimal ShadowSnapshotAt implementation for the classify tests below.
type shadowSnap struct {
	at time.Time
}

func (s shadowSnap) ShadowSnapshotAt() time.Time { return s.at }

// shadowSnapWithLateRows additionally implements ShadowLateRowCounter, bound to a fixed
// count/error pair — standing in for a real surface's own closure-bound count query
// (ShadowLateRowCounter's own doc comment: "whatever the closure that built this ClickHouse
// result already has bound").
type shadowSnapWithLateRows struct {
	shadowSnap
	count int
	err   error
}

func (s shadowSnapWithLateRows) ShadowLateRowCount(ctx context.Context, since time.Time) (int, error) {
	return s.count, s.err
}

func TestClassifyShadowDiff_NeitherSideImplementsSnapshot_StaysMismatch(t *testing.T) {
	result, late := ClassifyShadowDiff(context.Background(), []ShadowFieldDiff{{Path: "x", Numeric: true, GotNumeric: 1, WantNumeric: 0}}, "got", "want", time.Time{})
	if result != "mismatch" || late != 0 {
		t.Errorf("result=%q late=%d, want mismatch/0", result, late)
	}
}

func TestClassifyShadowDiff_OnlyGotImplementsSnapshot_StaysMismatch(t *testing.T) {
	got := shadowSnapWithLateRows{shadowSnap: shadowSnap{at: time.Now()}, count: 5}
	result, late := ClassifyShadowDiff(context.Background(), []ShadowFieldDiff{{Path: "x", Numeric: true, GotNumeric: 1, WantNumeric: 0}}, got, "want", time.Time{})
	if result != "mismatch" || late != 0 {
		t.Errorf("result=%q late=%d, want mismatch/0 (want has no ShadowSnapshotAt)", result, late)
	}
}

func TestClassifyShadowDiff_NoLateRowCounter_StaysMismatch(t *testing.T) {
	got := shadowSnap{at: time.Now()}
	want := shadowSnap{at: time.Now()}
	result, late := ClassifyShadowDiff(context.Background(), []ShadowFieldDiff{{Path: "x", Numeric: true, GotNumeric: 1, WantNumeric: 0}}, got, want, time.Time{})
	if result != "mismatch" || late != 0 {
		t.Errorf("result=%q late=%d, want mismatch/0 (got has no ShadowLateRowCounter)", result, late)
	}
}

func TestClassifyShadowDiff_ZeroLateRowsNeverSkewsAQuietSurface(t *testing.T) {
	now := time.Now()
	got := shadowSnapWithLateRows{shadowSnap: shadowSnap{at: now}, count: 0}
	want := shadowSnap{at: now}
	result, late := ClassifyShadowDiff(context.Background(), []ShadowFieldDiff{{Path: "x", Numeric: true, GotNumeric: 1, WantNumeric: 0}}, got, want, time.Time{})
	if result != "mismatch" || late != 0 {
		t.Errorf("result=%q late=%d, want mismatch/0 (lateRows == 0 must never classify skew)", result, late)
	}
}

func TestClassifyShadowDiff_LateRowCountErrors_StaysMismatch(t *testing.T) {
	now := time.Now()
	got := shadowSnapWithLateRows{shadowSnap: shadowSnap{at: now}, count: 5, err: errors.New("boom")}
	want := shadowSnap{at: now}
	result, late := ClassifyShadowDiff(context.Background(), []ShadowFieldDiff{{Path: "x", Numeric: true, GotNumeric: 1, WantNumeric: 0}}, got, want, time.Time{})
	if result != "mismatch" || late != 0 {
		t.Errorf("result=%q late=%d, want mismatch/0 on a measurement error", result, late)
	}
}

func TestClassifyShadowDiff_WithinMagnitude_IsIngestSkew(t *testing.T) {
	now := time.Now()
	got := shadowSnapWithLateRows{shadowSnap: shadowSnap{at: now}, count: 3}
	want := shadowSnap{at: now}
	diffs := []ShadowFieldDiff{{Path: "Stats.Pageviews", Numeric: true, GotNumeric: 101, WantNumeric: 100}}
	result, late := ClassifyShadowDiff(context.Background(), diffs, got, want, time.Time{})
	if result != "ingest_skew" || late != 3 {
		t.Errorf("result=%q late=%d, want ingest_skew/3", result, late)
	}
}

func TestClassifyShadowDiff_ExceedsMagnitude_StaysMismatch(t *testing.T) {
	now := time.Now()
	got := shadowSnapWithLateRows{shadowSnap: shadowSnap{at: now}, count: 1}
	want := shadowSnap{at: now}
	diffs := []ShadowFieldDiff{{Path: "Stats.Pageviews", Numeric: true, GotNumeric: 110, WantNumeric: 100}}
	result, late := ClassifyShadowDiff(context.Background(), diffs, got, want, time.Time{})
	if result != "mismatch" || late != 1 {
		t.Errorf("result=%q late=%d, want mismatch/1 (diff of 10 exceeds 1 measured late row)", result, late)
	}
}

func TestClassifyShadowDiff_NonNumericDiffNeverSkewsEvenWithLateRows(t *testing.T) {
	now := time.Now()
	got := shadowSnapWithLateRows{shadowSnap: shadowSnap{at: now}, count: 1000}
	want := shadowSnap{at: now}
	// A nilness diff is never a "magnitude" — no number of late rows explains a shape one side
	// did not see AT ALL, mirroring shadowDiffExplainedByLateRows' own default-case rule.
	diffs := []ShadowFieldDiff{{Path: "Scroll.nilness"}}
	result, late := ClassifyShadowDiff(context.Background(), diffs, got, want, time.Time{})
	if result != "mismatch" || late != 1000 {
		t.Errorf("result=%q late=%d, want mismatch/1000 (a non-numeric diff can never be explained)", result, late)
	}
}

func TestClassifyShadowDiff_RangeEndBeforeSnapshot_StaysStrict(t *testing.T) {
	snapshotAt := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	got := shadowSnapWithLateRows{shadowSnap: shadowSnap{at: snapshotAt}, count: 5}
	want := shadowSnap{at: snapshotAt}
	diffs := []ShadowFieldDiff{{Path: "Stats.Pageviews", Numeric: true, GotNumeric: 101, WantNumeric: 100}}
	rangeEnd := snapshotAt.Add(-time.Hour) // the request's own range is already fully closed
	result, late := ClassifyShadowDiff(context.Background(), diffs, got, want, rangeEnd)
	if result != "mismatch" || late != 0 {
		t.Errorf("result=%q late=%d, want mismatch/0 (range already closed w.r.t. the CH snapshot — never measured)", result, late)
	}
}

func TestClassifyShadowDiff_RangeEndAtOrAfterSnapshot_StillMeasures(t *testing.T) {
	snapshotAt := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	got := shadowSnapWithLateRows{shadowSnap: shadowSnap{at: snapshotAt}, count: 5}
	want := shadowSnap{at: snapshotAt}
	diffs := []ShadowFieldDiff{{Path: "Stats.Pageviews", Numeric: true, GotNumeric: 101, WantNumeric: 100}}
	rangeEnd := snapshotAt.Add(time.Hour) // the range reaches up to (and past) the snapshot
	result, late := ClassifyShadowDiff(context.Background(), diffs, got, want, rangeEnd)
	if result != "ingest_skew" || late != 5 {
		t.Errorf("result=%q late=%d, want ingest_skew/5", result, late)
	}
}

// ─── PULSE-291 part B: the late-row window anchors at min(pgSnapshot, chSnapshot) ────────────────

// shadowSnapSinceSpy is a pointer-receiver ShadowSnapshotAt/ShadowLateRowCounter fixture that
// records the exact `since` ClassifyShadowDiff passed to ShadowLateRowCount — the existing
// shadowSnapWithLateRows (value receiver, fixed count/err) cannot report back what it was called
// with, which is exactly what these tests need to pin.
type shadowSnapSinceSpy struct {
	at    time.Time
	count int
	since time.Time
}

func (s *shadowSnapSinceSpy) ShadowSnapshotAt() time.Time { return s.at }
func (s *shadowSnapSinceSpy) ShadowLateRowCount(ctx context.Context, since time.Time) (int, error) {
	s.since = since
	return s.count, nil
}

func TestClassifyShadowDiff_PGSnapshotEarlierThanCH_WidensWindowToPG(t *testing.T) {
	chAt := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	pgAt := chAt.Add(-5 * time.Second) // Postgres ran 5s before the (later) ClickHouse snapshot
	got := &shadowSnapSinceSpy{at: chAt, count: 5}
	want := shadowSnap{at: pgAt}
	diffs := []ShadowFieldDiff{{Path: "Stats.Pageviews", Numeric: true, GotNumeric: 101, WantNumeric: 100}}

	result, late := ClassifyShadowDiff(context.Background(), diffs, got, want, time.Time{})
	if result != "ingest_skew" || late != 5 {
		t.Fatalf("result=%q late=%d, want ingest_skew/5", result, late)
	}
	wantSince := pgAt.Add(-ShadowSkewMargin)
	if !got.since.Equal(wantSince) {
		t.Errorf("ShadowLateRowCount was called with since=%v, want %v (pgSnapshotAt - ShadowSkewMargin — the EARLIER of the two snapshots, not chSnapshotAt alone)", got.since, wantSince)
	}
}

func TestClassifyShadowDiff_PGSnapshotLaterThanCH_WindowStaysAtCH(t *testing.T) {
	chAt := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	pgAt := chAt.Add(5 * time.Second) // Postgres ran AFTER the ClickHouse snapshot — unusual, but
	// the anchor must stay at the EARLIER instant (chAt), never move later.
	got := &shadowSnapSinceSpy{at: chAt, count: 5}
	want := shadowSnap{at: pgAt}
	diffs := []ShadowFieldDiff{{Path: "Stats.Pageviews", Numeric: true, GotNumeric: 101, WantNumeric: 100}}

	result, late := ClassifyShadowDiff(context.Background(), diffs, got, want, time.Time{})
	if result != "ingest_skew" || late != 5 {
		t.Fatalf("result=%q late=%d, want ingest_skew/5", result, late)
	}
	wantSince := chAt.Add(-ShadowSkewMargin)
	if !got.since.Equal(wantSince) {
		t.Errorf("ShadowLateRowCount was called with since=%v, want %v (chSnapshotAt - ShadowSkewMargin, the earlier of the two)", got.since, wantSince)
	}
}

func TestClassifyShadowDiff_PGSnapshotZero_FallsBackToCHSnapshotAlone(t *testing.T) {
	chAt := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	got := &shadowSnapSinceSpy{at: chAt, count: 5}
	want := shadowSnap{} // zero snapshot — e.g. a caller that implements ShadowSnapshotAt but
	// never set a meaningful instant; must behave exactly as before this change.
	diffs := []ShadowFieldDiff{{Path: "Stats.Pageviews", Numeric: true, GotNumeric: 101, WantNumeric: 100}}

	result, late := ClassifyShadowDiff(context.Background(), diffs, got, want, time.Time{})
	if result != "ingest_skew" || late != 5 {
		t.Fatalf("result=%q late=%d, want ingest_skew/5", result, late)
	}
	wantSince := chAt.Add(-ShadowSkewMargin)
	if !got.since.Equal(wantSince) {
		t.Errorf("ShadowLateRowCount was called with since=%v, want %v (a zero pg snapshot must never win the min)", got.since, wantSince)
	}
}

// ─── shadowDiffWithinMagnitude (direct, white-box) ─────────────────────────────────────────────

func TestShadowDiffWithinMagnitude_EmptyDiffsIsFalse(t *testing.T) {
	if shadowDiffWithinMagnitude(nil, 5) {
		t.Error("no diffs at all should never report \"within magnitude\" (there is nothing to explain, so this path is never reached by ClassifyShadowDiff, but the helper itself must not assume it is)")
	}
}

func TestShadowDiffWithinMagnitude_MixOfBoundedDiffs(t *testing.T) {
	diffs := []ShadowFieldDiff{
		{Path: "a", Numeric: true, GotNumeric: 10, WantNumeric: 9},
		{Path: "b", Numeric: true, GotNumeric: 5, WantNumeric: 7},
	}
	if !shadowDiffWithinMagnitude(diffs, 2) {
		t.Error("both diffs have magnitude <= 2, want true")
	}
	if shadowDiffWithinMagnitude(diffs, 1) {
		t.Error("the second diff has magnitude 2 > 1, want false")
	}
}

// ─── shadowFloatsClose (direct, white-box) ─────────────────────────────────────────────────────

func TestShadowFloatsClose_MirrorsP224vFloatsClose(t *testing.T) {
	if !shadowFloatsClose(0, 0) {
		t.Error("0 vs 0 should be close")
	}
	if shadowFloatsClose(0.0000001, 0) {
		t.Error("non-zero vs exact zero should NOT be close")
	}
	if !shadowFloatsClose(100.0, 100.0*(1+1e-10)) {
		t.Error("a relative difference well inside 1e-9 should be close")
	}
	if shadowFloatsClose(100.0, 101.0) {
		t.Error("a 1% relative difference should not be close")
	}
}
