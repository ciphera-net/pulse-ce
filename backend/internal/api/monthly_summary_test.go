package api

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/jobs"
)

// monthRangeStore is the fake report store that also remembers the range and limit of every read the monthly summary
// makes, so a test can say which instants each one asked for.
type monthRangeStore struct {
	*fakeReportStore
	mu     sync.Mutex
	ranges map[string][][2]time.Time // read → [start, end] of each call
	limits map[string]int            // read → the limit it asked for
}

func newMonthRangeStore(f *fakeReportStore) *monthRangeStore {
	return &monthRangeStore{fakeReportStore: f, ranges: map[string][][2]time.Time{}, limits: map[string]int{}}
}

func (m *monthRangeStore) note(read string, start, end time.Time, limit int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ranges[read] = append(m.ranges[read], [2]time.Time{start, end})
	m.limits[read] = limit
}

func (m *monthRangeStore) GetStatsForDateRange(ctx context.Context, siteID string, start, end time.Time, tz string) (*database.Stats, error) {
	m.note("stats", start, end, 0)
	return m.fakeReportStore.GetStatsForDateRange(ctx, siteID, start, end, tz)
}

func (m *monthRangeStore) GetTopPages(ctx context.Context, siteID string, start, end time.Time, limit int, filters []database.DimensionFilter) ([]*database.TopPage, error) {
	m.note("pages", start, end, limit)
	return m.fakeReportStore.GetTopPages(ctx, siteID, start, end, limit, filters)
}

func (m *monthRangeStore) GetTopReferrers(ctx context.Context, siteID string, start, end time.Time, limit int, filters []database.DimensionFilter) ([]*database.TopReferrer, error) {
	m.note("referrers", start, end, limit)
	return m.fakeReportStore.GetTopReferrers(ctx, siteID, start, end, limit, filters)
}

// TestMonthlySiteNumbersReadsBothMonthsInTheSitesTimezone: the month is the 1st 00:00 to the last day's final
// microsecond in the SITE's timezone, the month before likewise (across the DST change inside it), visitors are one
// range read per month, and the lists are the month's own.
func TestMonthlySiteNumbersReadsBothMonthsInTheSitesTimezone(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatal(err)
	}
	month := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	site := &database.Site{ID: "site-1", Domain: "example.com", Timezone: "Europe/Brussels"}
	f := newFakeReportStore(t, loc, month)
	f.referrers = []*database.TopReferrer{{Referrer: "Google", Visitors: 9}, {Referrer: "Direct", Visitors: 4}, {Referrer: "a.example", Visitors: 2}, {Referrer: "b.example", Visitors: 1}}
	f.pages = []*database.TopPage{{Path: "/"}, {Path: "/a"}, {Path: "/b"}, {Path: "/c"}}
	store := newMonthRangeStore(f)

	got, err := monthlySiteNumbers(context.Background(), store, site, month)
	if err != nil {
		t.Fatal(err)
	}
	if got.Visitors != 17240 || got.Pageviews != 41860 || got.VisitorsPrevious != 12493 || got.PageviewsPrevious != 29688 {
		t.Errorf("both months' totals: %+v", got)
	}
	if f.calls["stats"] != 1 || f.calls["prev stats"] != 1 {
		t.Errorf("one range read per month: %v", f.calls)
	}

	// * Brussels left summer time on 25 October 2026: November starts at 23:00 UTC on 31 October (CET), October at
	// * 22:00 UTC on 30 September (CEST), and each ends one microsecond before the next 1st 00:00 local.
	utc := func(y int, m time.Month, d, h int) time.Time { return time.Date(y, m, d, h, 0, 0, 0, time.UTC) }
	cur := [2]time.Time{utc(2026, 10, 31, 23), utc(2026, 11, 30, 23).Add(-time.Microsecond)}
	prev := [2]time.Time{utc(2026, 9, 30, 22), utc(2026, 10, 31, 23).Add(-time.Microsecond)}
	asked := func(read string, want [2]time.Time) bool {
		for _, r := range store.ranges[read] {
			if r[0].Equal(want[0]) && r[1].Equal(want[1]) {
				return true
			}
		}
		return false
	}
	if len(store.ranges["stats"]) != 2 || !asked("stats", cur) || !asked("stats", prev) {
		t.Errorf("stats ranges %v, want November %v and October %v", store.ranges["stats"], cur, prev)
	}
	for _, read := range []string{"pages", "referrers"} {
		if len(store.ranges[read]) != 1 || !asked(read, cur) {
			t.Errorf("%s read %v: the lists are the month's own, never the month before's: want %v", read, store.ranges[read], cur)
		}
	}
	if store.limits["pages"] != monthlySummaryTopN || store.limits["referrers"] != monthlySummarySourceRows {
		t.Errorf("list limits %v, want the weekly's: three pages, ten stored referrer rows", store.limits)
	}

	if !reflect.DeepEqual(got.TopPages, []string{"/", "/a", "/b"}) {
		t.Errorf("pages: %v", got.TopPages)
	}
	// Sources come back as stored, every row read (the job merges them by name before taking three).
	want := []jobs.MonthlySource{{Referrer: "Google", Visitors: 9}, {Referrer: "Direct", Visitors: 4}, {Referrer: "a.example", Visitors: 2}, {Referrer: "b.example", Visitors: 1}}
	if !reflect.DeepEqual(got.TopSources, want) {
		t.Errorf("sources: %+v", got.TopSources)
	}
	f.referrers = nil
	for i := 0; i < monthlySummarySourceRows+2; i++ {
		f.referrers = append(f.referrers, &database.TopReferrer{Referrer: fmt.Sprintf("s%d.example", i), Visitors: 20 - i})
	}
	if got, err = monthlySiteNumbers(context.Background(), store, site, month); err != nil || len(got.TopSources) != monthlySummarySourceRows {
		t.Errorf("at most the dashboard's ten rows: %d %v", len(got.TopSources), err)
	}

	// A month with nothing measured still answers non-nil lists.
	f.pages, f.referrers = nil, nil
	got, err = monthlySiteNumbers(context.Background(), store, site, month)
	if err != nil || got.TopPages == nil || got.TopSources == nil {
		t.Errorf("empty lists, never nil: %+v %v", got, err)
	}
}

// TestMonthlySiteNumbersMonthBoundaries: the month before is the calendar month before, across the year boundary, in a
// leap February and for a site with no timezone set (UTC), and a month's last day is its own, never a fixed 30 days.
func TestMonthlySiteNumbersMonthBoundaries(t *testing.T) {
	brussels, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatal(err)
	}
	at := func(loc *time.Location, y int, m time.Month, d int) time.Time {
		return time.Date(y, m, d, 0, 0, 0, 0, loc)
	}
	for _, tc := range []struct {
		name       string
		tz         string
		loc        *time.Location
		month      time.Time
		wantCurEnd time.Time // the last instant of the month
		wantPrev   time.Time // the previous month's first instant
	}{
		{"January reads the December before", "Europe/Brussels", brussels, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
			at(brussels, 2027, 2, 1).Add(-time.Microsecond), at(brussels, 2026, 12, 1)},
		{"December ends on the 31st", "Europe/Brussels", brussels, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			at(brussels, 2027, 1, 1).Add(-time.Microsecond), at(brussels, 2026, 11, 1)},
		{"a leap February has 29 days and follows a 31-day January", "Europe/Brussels", brussels, time.Date(2028, 2, 1, 0, 0, 0, 0, time.UTC),
			at(brussels, 2028, 3, 1).Add(-time.Microsecond), at(brussels, 2028, 1, 1)},
		{"March follows a 28-day February", "Europe/Brussels", brussels, time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC),
			at(brussels, 2027, 4, 1).Add(-time.Microsecond), at(brussels, 2027, 2, 1)},
		{"no timezone set reads UTC", "", time.UTC, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
			at(time.UTC, 2026, 12, 1).Add(-time.Microsecond), at(time.UTC, 2026, 10, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			site := &database.Site{ID: "site-1", Domain: "example.com", Timezone: tc.tz}
			store := newMonthRangeStore(newFakeReportStore(t, tc.loc, tc.month))
			if _, err := monthlySiteNumbers(context.Background(), store, site, tc.month); err != nil {
				t.Fatal(err)
			}
			start, _ := reportInstants(tc.month, tc.month, tc.loc)
			var sawCur, sawPrev bool
			for _, r := range store.ranges["stats"] {
				if r[0].Equal(start) && r[1].Equal(tc.wantCurEnd) {
					sawCur = true
				}
				// The previous month ends the instant before the month starts.
				if r[0].Equal(tc.wantPrev) && r[1].Equal(start.Add(-time.Microsecond)) {
					sawPrev = true
				}
			}
			if !sawCur || !sawPrev {
				t.Errorf("stats ranges %v: want the month %v to %v and the month before from %v to %v", store.ranges["stats"],
					start, tc.wantCurEnd, tc.wantPrev, start.Add(-time.Microsecond))
			}
		})
	}
}
