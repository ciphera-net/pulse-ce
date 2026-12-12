package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestSiteMomentsLedgerOnlyMovesForward pins migration 283's ledger: a row reads back as written; checked_through never
// moves back (a slower replica's older pass cannot rewind it); highest_mark only rises (a total that fell after the
// retention purge never lowers it); the first day and the last best-day send are kept once set; a mark that is not one
// of the five is refused. Self-skips without TEST_DATABASE_URL; named in
// ci/selectors/test/integration/internal/database/site-moments.txt.
func TestSiteMomentsLedgerOnlyMovesForward(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := uuid.NewString() // the ledger keeps no foreign key: any id is a row
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM site_moments WHERE site_id = $1`, site) })
	d := func(s string) time.Time {
		t.Helper()
		v, err := time.Parse("2006-01-02", s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	p := func(s string) *time.Time { v := d(s); return &v }
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	read := func() database.SiteMoments {
		t.Helper()
		all, err := c.ListSiteMoments(ctx)
		if err != nil {
			t.Fatal(err)
		}
		m, ok := all[site]
		if !ok {
			t.Fatal("the row was not listed")
		}
		return m
	}

	first := database.SiteMoments{SiteID: site, FirstDay: d("2026-09-01"), CheckedThrough: d("2026-11-25"), DaysWithVisits: 70,
		RecordVisitors: 380, RecordDay: p("2026-09-03"), VisitorsTotal: 1100, HighestMark: 1000, BestDaySentOn: p("2026-11-20")}
	if err := c.SaveSiteMoments(ctx, first, now); err != nil {
		t.Fatal(err)
	}
	got := read()
	if !got.FirstDay.Equal(first.FirstDay) || !got.CheckedThrough.Equal(first.CheckedThrough) || got.DaysWithVisits != 70 ||
		got.RecordVisitors != 380 || got.RecordDay == nil || !got.RecordDay.Equal(d("2026-09-03")) || got.VisitorsTotal != 1100 ||
		got.HighestMark != 1000 || got.BestDaySentOn == nil || !got.BestDaySentOn.Equal(d("2026-11-20")) {
		t.Fatalf("read back %+v", got)
	}

	// A newer pass: the total fell (the purge), no send this time, another first day offered: the mark, the send and the
	// first day are kept, the rest moves.
	next := database.SiteMoments{SiteID: site, FirstDay: d("2026-10-01"), CheckedThrough: d("2026-11-26"), DaysWithVisits: 71,
		RecordVisitors: 412, RecordDay: p("2026-11-26"), VisitorsTotal: 900, HighestMark: 100}
	if err := c.SaveSiteMoments(ctx, next, now); err != nil {
		t.Fatal(err)
	}
	got = read()
	if got.HighestMark != 1000 || got.BestDaySentOn == nil || !got.FirstDay.Equal(d("2026-09-01")) ||
		!got.CheckedThrough.Equal(d("2026-11-26")) || got.RecordVisitors != 412 || got.VisitorsTotal != 900 {
		t.Errorf("after a newer pass %+v", got)
	}

	// An older pass (another replica, behind) changes nothing.
	old := next
	old.CheckedThrough, old.RecordVisitors = d("2026-11-24"), 1
	if err := c.SaveSiteMoments(ctx, old, now); err != nil {
		t.Fatal(err)
	}
	if got = read(); !got.CheckedThrough.Equal(d("2026-11-26")) || got.RecordVisitors != 412 {
		t.Errorf("an older pass rewound the row: %+v", got)
	}

	// A mark that is not one of the five is refused by the table (a new row, so no conflict path decides it).
	other := uuid.NewString()
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM site_moments WHERE site_id = $1`, other) })
	bad := next
	bad.SiteID, bad.HighestMark = other, 500
	if err := c.SaveSiteMoments(ctx, bad, now); err == nil {
		t.Error("highest_mark 500 must be refused")
	}
}
