package database_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/pagedecay"
)

// The pure halves of page_daily on ClickHouse (PUL-17 Phase 2), tested without a database. The
// DB-backed checks live in chread_page_daily_readers_test.go.

// TestPageDailyCHDiffWritesOnlyWhatChanged pins the write rule: an unchanged path is not written
// at all (the PULSE-193 write storm, one database over), a changed or new path is, and a path
// that left the day is tombstoned — the prune, which is what keeps a path whose only session was
// convicted from staying in the rollup forever.
//
// MUTATION CHECK: drop the `continue` for an unchanged path and /same is written; drop the
// tombstone loop and /gone survives.
func TestPageDailyCHDiffWritesOnlyWhatChanged(t *testing.T) {
	current := []database.PageDailyRow{
		{Path: "/same", Pageviews: 3, Visitors: 2},
		{Path: "/more", Pageviews: 1, Visitors: 1},
		{Path: "/visitors", Pageviews: 4, Visitors: 1},
		{Path: "/gone", Pageviews: 7, Visitors: 7},
	}
	next := []database.PageDailyRow{
		{Path: "/visitors", Pageviews: 4, Visitors: 2}, // pageviews equal, visitors not: still a change
		{Path: "/same", Pageviews: 3, Visitors: 2},
		{Path: "/more", Pageviews: 2, Visitors: 1},
		{Path: "/new", Pageviews: 1, Visitors: 1},
	}
	up, tomb := database.PageDailyCHDiff(current, next)
	wantUp := []database.PageDailyRow{
		{Path: "/more", Pageviews: 2, Visitors: 1},
		{Path: "/new", Pageviews: 1, Visitors: 1},
		{Path: "/visitors", Pageviews: 4, Visitors: 2},
	}
	if !reflect.DeepEqual(up, wantUp) {
		t.Fatalf("upserts = %+v, want %+v", up, wantUp)
	}
	if !reflect.DeepEqual(tomb, []string{"/gone"}) {
		t.Fatalf("tombstones = %v, want [/gone]", tomb)
	}

	// A day recomputed to nothing tombstones every path; an unchanged day writes nothing.
	if up, tomb := database.PageDailyCHDiff(current, nil); len(up) != 0 || len(tomb) != 4 {
		t.Fatalf("day emptied: upserts %v tombstones %v, want none and 4", up, tomb)
	}
	if up, tomb := database.PageDailyCHDiff(current, current); len(up) != 0 || len(tomb) != 0 {
		t.Fatalf("unchanged day: upserts %v tombstones %v, want nothing written", up, tomb)
	}
}

// TestPageDecaySiteHistoryAnswersLikeThePerCallReads proves the in-memory History over one site's
// snapshot answers what per-call reads of the window would for every question pagedecay.Evaluate
// asks — sub-ranges of the window, absent days absent — and refuses a question it did not read
// instead of answering it short.
//
// MUTATION CHECK: make covers() always true and the out-of-window question returns a truncated
// series instead of an error; drop the day filter and the recent window returns baseline days.
func TestPageDecaySiteHistoryAnswersLikeThePerCallReads(t *testing.T) {
	s := &database.PageDecaySite{
		From: "2026-01-01", To: "2026-01-10",
		Candidates: []string{"/p"},
		SiteDays:   []pagedecay.Day{"2026-01-01", "2026-01-02", "2026-01-05", "2026-01-09", "2026-01-10"},
		Series: map[string][]pagedecay.DayCount{
			"/p": {{Day: "2026-01-02", Pageviews: 3}, {Day: "2026-01-09", Pageviews: 1}, {Day: "2026-01-10", Pageviews: 2}},
		},
	}
	h := s.History(nil)

	days, err := h.SiteDays("site", "2026-01-02", "2026-01-09")
	if err != nil {
		t.Fatal(err)
	}
	if want := []pagedecay.Day{"2026-01-02", "2026-01-05", "2026-01-09"}; !reflect.DeepEqual(days, want) {
		t.Fatalf("SiteDays = %v, want %v", days, want)
	}
	ser, err := h.PathSeries("site", "/p", "2026-01-03", "2026-01-10")
	if err != nil {
		t.Fatal(err)
	}
	if want := []pagedecay.DayCount{{Day: "2026-01-09", Pageviews: 1}, {Day: "2026-01-10", Pageviews: 2}}; !reflect.DeepEqual(ser, want) {
		t.Fatalf("PathSeries = %v, want %v — a day with no row stays absent (a zero is pagedecay's call)", ser, want)
	}
	if ser, err := h.PathSeries("site", "/p", "2026-01-03", "2026-01-04"); err != nil || len(ser) != 0 {
		t.Fatalf("a sub-range with no rows: %v %v, want empty", ser, err)
	}

	// Outside the window, or a path that is not a candidate: an error, never a short answer.
	if _, err := h.PathSeries("site", "/p", "2025-12-31", "2026-01-10"); err == nil {
		t.Fatal("a range reaching before the loaded window was answered from it")
	}
	if _, err := h.SiteDays("site", "2026-01-01", "2026-01-11"); err == nil {
		t.Fatal("a range reaching after the loaded window was answered from it")
	}
	if _, err := h.PathSeries("site", "/not-a-candidate", "2026-01-01", "2026-01-10"); err == nil {
		t.Fatal("a non-candidate path was answered (as empty) from a snapshot that never read it")
	}
}

// TestPageDecaySiteHistoryEvaluatesLikeTheSnapshotItWasBuiltFrom runs pagedecay.Evaluate through
// the snapshot and through a plain in-memory History holding the same rows, and expects the same
// verdict — the snapshot changes where the rows come from, never what the model decides.
func TestPageDecaySiteHistoryEvaluatesLikeTheSnapshotItWasBuiltFrom(t *testing.T) {
	const site = "s"
	day := pagedecay.Day("2026-04-10")
	from := pagedecay.Day("2025-12-28") // day - 103
	var siteDays []pagedecay.Day
	var series []pagedecay.DayCount
	for d := mustDay(t, from); !d.After(mustDay(t, day)); d = d.AddDate(0, 0, 1) {
		dd := pagedecay.Day(d.Format("2006-01-02"))
		if d.Day() == 13 { // a day the site recorded nothing: a gap, not a zero
			continue
		}
		siteDays = append(siteDays, dd)
		pv := 9.0
		if dd > "2026-03-27" {
			pv = 2 // the recent fortnight collapses
		}
		if d.Day()%5 == 0 {
			continue // the PAGE had no views on a measured day: a real zero
		}
		series = append(series, pagedecay.DayCount{Day: dd, Pageviews: pv})
	}
	snap := &database.PageDecaySite{From: from, To: day, Candidates: []string{"/p"}, SiteDays: siteDays,
		Series: map[string][]pagedecay.DayCount{"/p": series}}
	plain := mapHistory{days: siteDays, series: series}

	now := mustDay(t, "2026-04-12")
	got, err := pagedecay.Evaluate(snap.History(nil), pagedecay.Site{ID: site, Timezone: "Europe/Brussels"}, "/p", day, now)
	if err != nil {
		t.Fatal(err)
	}
	want, err := pagedecay.Evaluate(plain, pagedecay.Site{ID: site, Timezone: "Europe/Brussels"}, "/p", day, now)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("snapshot verdict %+v, plain %+v", got, want)
	}
	if !got.Fires() {
		t.Fatalf("fixture should decay (median 9 -> 2): %+v", got)
	}
}

type mapHistory struct {
	days   []pagedecay.Day
	series []pagedecay.DayCount
}

func (m mapHistory) PathSeries(_, _ string, from, to pagedecay.Day) ([]pagedecay.DayCount, error) {
	var out []pagedecay.DayCount
	for _, d := range m.series {
		if d.Day >= from && d.Day <= to {
			out = append(out, d)
		}
	}
	return out, nil
}

func (m mapHistory) SiteDays(_ string, from, to pagedecay.Day) ([]pagedecay.Day, error) {
	var out []pagedecay.Day
	for _, d := range m.days {
		if d >= from && d <= to {
			out = append(out, d)
		}
	}
	return out, nil
}

func mustDay(t *testing.T, d pagedecay.Day) time.Time {
	t.Helper()
	v, err := time.Parse("2006-01-02", string(d))
	if err != nil {
		t.Fatal(err)
	}
	return v
}
