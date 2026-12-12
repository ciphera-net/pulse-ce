package database

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// White-box, no database: the pure halves of the Visitors reads on per-day state
// (visitors_state.go) — the split of a request into served days and raw ranges, and the order of
// the recency walk's segments. an internal note §3.3.

func vsMustLoc(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func vsFmtRaw(rs []VisitorLiveRange) string {
	var parts []string
	for _, r := range rs {
		parts = append(parts, r.From.UTC().Format("01-02T15:04:05.000000")+"…"+r.To.UTC().Format("01-02T15:04:05.000000"))
	}
	return strings.Join(parts, " | ")
}

// TestBuildVisitorStatePlan: served days go to state with their generation; an unservable or
// unpinned closed day goes raw as [its midnight, next midnight − 1µs]; the two live ranges join
// raw; touching ranges merge (an unservable LAST closed day and today become one range), ranges
// separated by a served day do not.
//
// Mutations: dropping the unservable day from raw (a closed day served by NOTHING), or merging
// across a served day, each fails a case below.
func TestBuildVisitorStatePlan(t *testing.T) {
	loc := vsMustLoc(t, "Europe/Brussels")
	day := func(d int) time.Time { return time.Date(2026, 10, d, 0, 0, 0, 0, loc) }
	now := time.Date(2026, 10, 9, 15, 0, 0, 0, loc)

	// A floor-clamped start mid-day on the 3rd, through now: live[0] = the 3rd from 13:30, closed
	// the 4th..8th, live[1] = today.
	start := time.Date(2026, 10, 3, 13, 30, 0, 0, loc)
	closedFrom, closedTo, live := visitRollupArms(start, now, loc, now)
	var days []time.Time
	for d := closedFrom; d.Before(closedTo); d = d.AddDate(0, 0, 1) {
		days = append(days, d)
	}
	if len(days) != 5 || !days[0].Equal(day(4)) || !days[4].Equal(day(8)) {
		t.Fatalf("closed days %v; want the 4th..8th", days)
	}

	verdicts := []VisitorStateDay{
		{Day: day(4), Servable: true, Generation: 4},
		{Day: day(5), Servable: false, Generation: 5}, // built while open, say
		{Day: day(6), Servable: true, Generation: 6},
		// the 7th has no verdict at all (never built)
		{Day: day(8), Servable: false},
	}
	plan := buildVisitorStatePlan(days, verdicts, live)

	if strings.Join(plan.Days, ",") != "2026-10-04,2026-10-06" || fmt.Sprint(plan.Generations) != "[4 6]" {
		t.Fatalf("state days %v gens %v; want the 4th and 6th at generations 4 and 6", plan.Days, plan.Generations)
	}
	want := []VisitorLiveRange{
		{From: start, To: day(4).Add(-time.Nanosecond)},   // the partial first day (live[0])
		{From: day(5), To: day(6).Add(-time.Microsecond)}, // the 5th, unservable
		{From: day(7), To: now},                           // the 7th, 8th and today, touching
	}
	if len(plan.Raw) != len(want) {
		t.Fatalf("raw %s; want %s", vsFmtRaw(plan.Raw), vsFmtRaw(want))
	}
	for i := range want {
		if !plan.Raw[i].From.Equal(want[i].From) || !plan.Raw[i].To.Equal(want[i].To) {
			t.Fatalf("raw %s; want %s", vsFmtRaw(plan.Raw), vsFmtRaw(want))
		}
	}

	// Everything served and no live part (a closed historical range): no raw range at all.
	allServed := buildVisitorStatePlan(days, []VisitorStateDay{
		{Day: day(4), Servable: true, Generation: 1}, {Day: day(5), Servable: true, Generation: 1},
		{Day: day(6), Servable: true, Generation: 1}, {Day: day(7), Servable: true, Generation: 1},
		{Day: day(8), Servable: true, Generation: 1},
	}, [2]visitRange{disabledVisitRange(now), disabledVisitRange(now)})
	if len(allServed.Raw) != 0 || len(allServed.Days) != 5 {
		t.Fatalf("all served: %d state days, raw %s; want 5 and none", len(allServed.Days), vsFmtRaw(allServed.Raw))
	}
	// Nothing closed (a range that is all today): Days and Generations are empty, not nil — they
	// bind as ClickHouse arrays.
	todayOnly := buildVisitorStatePlan(nil, nil, [2]visitRange{disabledVisitRange(now), {from: day(9), to: now}})
	if todayOnly.Days == nil || todayOnly.Generations == nil || len(todayOnly.Raw) != 1 {
		t.Fatalf("today only: %+v", todayOnly)
	}
}

// TestVisitorStateSegmentsOrderAndRuns: the walk's segments are the plan's served days and raw
// ranges in time order — newest first for last_seen desc, oldest first for first_seen asc — with
// consecutive served days grouped in runs of 1, 2, 4 … and a raw range always its own segment.
// walkRecencySegments concatenates segment batches without a re-sort, so a segment out of time
// order is a wrong page (visitor_recency.go's own argument).
func TestVisitorStateSegmentsOrderAndRuns(t *testing.T) {
	loc := vsMustLoc(t, "Europe/Brussels")
	day := func(d int) time.Time { return time.Date(2026, 9, d, 0, 0, 0, 0, loc) }
	plan := VisitorStatePlan{Raw: []VisitorLiveRange{
		{From: day(5), To: day(6).Add(-time.Microsecond)}, // an unservable day between served ones
		{From: day(12), To: day(12).Add(15 * time.Hour)},  // today
	}}
	for d := 1; d <= 11; d++ {
		if d == 5 {
			continue
		}
		plan.Days = append(plan.Days, day(d).Format("2006-01-02"))
		plan.Generations = append(plan.Generations, uint64(d))
		plan.dayStarts = append(plan.dayStarts, day(d))
	}

	for _, desc := range []bool{true, false} {
		var calls []string
		arms := &VisitorStateArms{
			StateRecency: func(ctx context.Context, siteID string, days []string, gens []uint64, d bool, limit int) ([]VisitorRecencyCandidate, error) {
				calls = append(calls, "state:"+strings.Join(days, "+"))
				return nil, nil
			},
			RawRecency: func(ctx context.Context, siteID string, r VisitorLiveRange, d bool, limit int) ([]VisitorRecencyCandidate, error) {
				calls = append(calls, "raw:"+r.From.In(loc).Format("2006-01-02"))
				return nil, nil
			},
		}
		for _, seg := range visitorStateSegments(arms, "site", plan, desc) {
			if _, err := seg.fetch(context.Background(), 10); err != nil {
				t.Fatal(err)
			}
		}
		got := strings.Join(calls, " ")
		want := "state:2026-09-01 state:2026-09-02+2026-09-03 state:2026-09-04 raw:2026-09-05 " +
			"state:2026-09-06+2026-09-07+2026-09-08+2026-09-09+2026-09-10+2026-09-11 raw:2026-09-12"
		if desc {
			want = "raw:2026-09-12 state:2026-09-11 state:2026-09-10+2026-09-09 state:2026-09-08+2026-09-07+2026-09-06 " +
				"raw:2026-09-05 state:2026-09-04+2026-09-03+2026-09-02+2026-09-01"
		}
		if got != want {
			t.Errorf("desc=%v segments:\n  got  %s\n  want %s", desc, got, want)
		}
	}
}
