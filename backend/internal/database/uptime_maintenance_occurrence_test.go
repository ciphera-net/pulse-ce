package database

import (
	"testing"
	"time"
)

// Pure tests of planned work's occurrences (migration 315, phase 5): when a window's work goes on, read in the site's
// time zone. No database.

func brussels(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func local(t *testing.T, loc *time.Location, s string) time.Time {
	t.Helper()
	v, err := time.ParseInLocation("2006-01-02 15:04", s, loc)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// MUST FAIL ON: a weekly window that drifts an hour across a DST change (02:00 must stay 02:00 on the wall clock); a
// monthly window on the 31st landing in a month without one (time.Date moves 31 February to 3 March); an occurrence
// before the first; a once window repeating.
func TestUptimeMaintenanceOccurrences(t *testing.T) {
	loc := brussels(t)
	// Tuesday 20 October 2026, 02:00 to 03:00 Brussels (summer time), every week: the 27th's falls after the clocks go back
	// (25 October), still at 02:00 on the wall.
	weekly := &UptimeMaintenanceWindow{StartsAt: local(t, loc, "2026-10-20 02:00"), EndsAt: local(t, loc, "2026-10-20 03:00"), Repeats: "weekly"}
	occ, ok := weekly.OccurrenceAt(local(t, loc, "2026-10-27 02:30"), loc)
	if !ok || !occ.Start.Equal(local(t, loc, "2026-10-27 02:00")) || !occ.End.Equal(local(t, loc, "2026-10-27 03:00")) {
		t.Errorf("a week later, after the clocks went back: %v %v", occ, ok)
	}
	if _, ok := weekly.OccurrenceAt(local(t, loc, "2026-10-28 02:30"), loc); ok {
		t.Error("a Wednesday inside a Tuesday window")
	}
	if _, ok := weekly.OccurrenceAt(local(t, loc, "2026-10-13 02:30"), loc); ok {
		t.Error("an occurrence before the first")
	}

	// The 31st of each month: none in November, the next on 31 December.
	monthly := &UptimeMaintenanceWindow{StartsAt: local(t, loc, "2026-10-31 23:00"), EndsAt: local(t, loc, "2026-11-01 01:00"), Repeats: "monthly"}
	got := monthly.OccurrencesBetween(local(t, loc, "2026-10-01 00:00"), local(t, loc, "2027-01-15 00:00"), loc, 10)
	if len(got) != 2 || !got[0].Start.Equal(local(t, loc, "2026-10-31 23:00")) || !got[1].Start.Equal(local(t, loc, "2026-12-31 23:00")) {
		t.Fatalf("monthly on the 31st: %v", got)
	}
	// Work through midnight ends on the next day.
	if !got[1].End.Equal(local(t, loc, "2027-01-01 01:00")) {
		t.Errorf("through midnight: ends %v", got[1].End.In(loc))
	}
	if occ, ok := monthly.OccurrenceAt(local(t, loc, "2027-01-01 00:30"), loc); !ok || !occ.Start.Equal(got[1].Start) {
		t.Errorf("after midnight inside the work that began the day before: %v %v", occ, ok)
	}

	once := &UptimeMaintenanceWindow{StartsAt: local(t, loc, "2026-12-09 02:00"), EndsAt: local(t, loc, "2026-12-09 03:00"), Repeats: "once"}
	if all := once.OccurrencesBetween(local(t, loc, "2026-12-01 00:00"), local(t, loc, "2027-02-01 00:00"), loc, 10); len(all) != 1 {
		t.Errorf("a once window: %v", all)
	}
	next, ok := once.NextOccurrence(local(t, loc, "2026-12-08 20:00"), loc)
	if !ok || !next.Start.Equal(local(t, loc, "2026-12-09 02:00")) {
		t.Errorf("the next: %v %v", next, ok)
	}
}

// "End the work now" ends that one occurrence at the moment it was asked, and only that one.
//
// MUST FAIL ON: the ended occurrence still going on after the end; the next week's occurrence ended too.
func TestUptimeMaintenanceEndedEarly(t *testing.T) {
	loc := brussels(t)
	start := local(t, loc, "2026-12-08 01:00")
	endedAt := local(t, loc, "2026-12-08 01:20")
	w := &UptimeMaintenanceWindow{StartsAt: start, EndsAt: local(t, loc, "2026-12-08 02:00"), Repeats: "weekly", EndedOccurrence: &start, EndedEarlyAt: &endedAt}
	if _, ok := w.OccurrenceAt(local(t, loc, "2026-12-08 01:10"), loc); !ok {
		t.Error("before the end it was going on")
	}
	if _, ok := w.OccurrenceAt(local(t, loc, "2026-12-08 01:30"), loc); ok {
		t.Error("still going on after it was ended")
	}
	if occ, ok := w.OccurrenceAt(local(t, loc, "2026-12-15 01:30"), loc); !ok || !occ.End.Equal(local(t, loc, "2026-12-15 02:00")) {
		t.Errorf("next week's: %v %v, want it whole", occ, ok)
	}
}
