package database

// Pure tests (no database) for the recency walk, walkRecencySegments (visitor_recency.go): the
// two decidable sorts' page is chosen by walking time-ordered segments and stopping as soon as
// enough distinct keys are locked in. Per-day state walks served days and raw ranges this way
// (visitors_state.go), so the walk's own contract is tested here against a brute-force oracle over
// in-memory segments — every candidate of every segment, each key's extremum taken over all of
// them, sorted — rather than through visit_rollup rows inserted by hand, as these tests did until
// that table was retired (09/10-10-2026).

import (
	"context"
	"fmt"
	"sort"
	"testing"
	"time"
)

// memSegment is one segment's candidates, already in the segment's own walk order; fetch returns
// the first `limit` of them and counts how often it was asked.
type memSegment struct {
	cands []recencyCandidate
	calls int
}

func (m *memSegment) segment() recencySegment {
	return recencySegment{fetch: func(_ context.Context, limit int) ([]recencyCandidate, error) {
		m.calls++
		if limit > len(m.cands) {
			limit = len(m.cands)
		}
		return append([]recencyCandidate(nil), m.cands[:limit]...), nil
	}}
}

// memDay builds one day's segment: each key's extremum on that day (its MAX for desc, its MIN for
// asc), ordered as the SQL orders it — extremum, then vkey ASC.
func memDay(desc bool, byKey map[string]time.Time) *memSegment {
	m := &memSegment{}
	for k, ts := range byKey {
		m.cands = append(m.cands, recencyCandidate{vkey: k, extremum: ts})
	}
	sort.Slice(m.cands, func(i, j int) bool {
		a, b := m.cands[i], m.cands[j]
		if !a.extremum.Equal(b.extremum) {
			if desc {
				return a.extremum.After(b.extremum)
			}
			return a.extremum.Before(b.extremum)
		}
		return a.vkey < b.vkey
	})
	return m
}

// bruteForceRecency is the oracle: every key's whole-range extremum, sorted, first `need`.
func bruteForceRecency(desc bool, days []map[string]time.Time, need int) []recencyCandidate {
	best := map[string]time.Time{}
	for _, d := range days {
		for k, ts := range d {
			if cur, ok := best[k]; !ok || (desc && ts.After(cur)) || (!desc && ts.Before(cur)) {
				best[k] = ts
			}
		}
	}
	all := memDay(desc, best).cands
	if len(all) > need {
		all = all[:need]
	}
	return all
}

// recencyFixtureDays is four consecutive days, oldest first: day0 two visitors, day1 three, day2
// one plus a RETURNING visitor also seen on day0 (its last_seen is day2's touch, its first_seen
// day0's), day3 two — and two keys tied on the instant on day1, so `vkey ASC` decides.
func recencyFixtureDays() []map[string]time.Time {
	base := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	at := func(day, h int) time.Time { return base.AddDate(0, 0, day).Add(time.Duration(h) * time.Hour) }
	return []map[string]time.Time{
		{"a1": at(0, 1), "a2": at(0, 2), "returning": at(0, 3)},
		{"b1": at(1, 1), "b2": at(1, 2), "b3": at(1, 2)},
		{"c1": at(2, 1), "returning": at(2, 2)},
		{"d1": at(3, 1), "d2": at(3, 2)},
	}
}

func TestWalkRecencySegmentsMatchesBruteForce(t *testing.T) {
	days := recencyFixtureDays()
	for _, desc := range []bool{true, false} {
		for _, need := range []int{1, 2, 3, 4, 5, 6, 8, 9, 100} {
			t.Run(fmt.Sprintf("desc=%v need=%d", desc, need), func(t *testing.T) {
				var segs []recencySegment
				order := []int{0, 1, 2, 3}
				if desc {
					order = []int{3, 2, 1, 0} // newest first for last_seen desc
				}
				for _, i := range order {
					segs = append(segs, memDay(desc, days[i]).segment())
				}
				got, err := walkRecencySegments(context.Background(), segs, need)
				if err != nil {
					t.Fatal(err)
				}
				want := bruteForceRecency(desc, days, need)
				if fmt.Sprint(got) != fmt.Sprint(want) {
					t.Errorf("walk %v\n want %v", got, want)
				}
			})
		}
	}
	// The returning visitor: locked in at its LATER touch walking newest-first, ahead of every day0
	// and day1 key.
	got, _ := walkRecencySegments(context.Background(), []recencySegment{
		memDay(true, days[3]).segment(), memDay(true, days[2]).segment(),
		memDay(true, days[1]).segment(), memDay(true, days[0]).segment()}, 100)
	if got[2].vkey != "returning" || !got[2].extremum.Equal(days[2]["returning"]) {
		t.Errorf("desc walk %v: want the returning visitor third (after day3's two), at its day2 touch", got)
	}
}

// TestWalkRecencySegmentsReasksASegmentWhenOverlapEatsTheLimit: a segment that returns exactly the
// limit asked for, all of it keys an earlier segment already locked in, is asked again with a
// doubled limit — moving on instead would make a day whose visitors were also seen on a newer day
// look emptier than it is and skip its own new keys.
func TestWalkRecencySegmentsReasksASegmentWhenOverlapEatsTheLimit(t *testing.T) {
	base := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	newer := map[string]time.Time{"k1": base.AddDate(0, 0, 1).Add(time.Hour), "k2": base.AddDate(0, 0, 1).Add(2 * time.Hour)}
	// The older day's first two candidates (its latest touches) are k1 and k2 again; its own new
	// key k3 comes third.
	older := map[string]time.Time{"k1": base.Add(23 * time.Hour), "k2": base.Add(22 * time.Hour), "k3": base.Add(time.Hour)}
	n, o := memDay(true, newer), memDay(true, older)
	got, err := walkRecencySegments(context.Background(), []recencySegment{n.segment(), o.segment()}, 3)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(got) != fmt.Sprint(bruteForceRecency(true, []map[string]time.Time{newer, older}, 3)) || len(got) != 3 || got[2].vkey != "k3" {
		t.Fatalf("walk %v: want k2, k1 from the newer day, then k3 from the older", got)
	}
	if o.calls != 3 {
		t.Errorf("older segment asked %d times, want 3 (limit 1, 2 and 4: each full batch held only keys already seen)", o.calls)
	}
}
