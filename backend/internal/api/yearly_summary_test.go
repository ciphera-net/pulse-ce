package api

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/jobs"
)

// yearRecordingStore is the fake report store that remembers, for every read the yearly summary makes, the range and
// limit it asked for, the interval of a series, and the CH consumer its context carried.
type yearRecordingStore struct {
	*fakeReportStore
	mu        sync.Mutex
	ranges    map[string][][2]time.Time
	limits    map[string]int
	intervals []string
	consumers map[string][]string // read → the consumer mark of each call ("" when unmarked)
}

func newYearRecordingStore(f *fakeReportStore) *yearRecordingStore {
	return &yearRecordingStore{fakeReportStore: f, ranges: map[string][][2]time.Time{}, limits: map[string]int{}, consumers: map[string][]string{}}
}

func (s *yearRecordingStore) note(ctx context.Context, read string, start, end time.Time, limit int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ranges[read] = append(s.ranges[read], [2]time.Time{start, end})
	s.limits[read] = limit
	mark, _ := chConsumer(ctx)
	s.consumers[read] = append(s.consumers[read], mark)
}

func (s *yearRecordingStore) GetStatsForDateRange(ctx context.Context, siteID string, start, end time.Time, tz string) (*database.Stats, error) {
	s.note(ctx, "stats", start, end, 0)
	return s.fakeReportStore.GetStatsForDateRange(ctx, siteID, start, end, tz)
}

func (s *yearRecordingStore) GetTopPages(ctx context.Context, siteID string, start, end time.Time, limit int, filters []database.DimensionFilter) ([]*database.TopPage, error) {
	s.note(ctx, "pages", start, end, limit)
	return s.fakeReportStore.GetTopPages(ctx, siteID, start, end, limit, filters)
}

func (s *yearRecordingStore) GetTopReferrers(ctx context.Context, siteID string, start, end time.Time, limit int, filters []database.DimensionFilter) ([]*database.TopReferrer, error) {
	s.note(ctx, "referrers", start, end, limit)
	return s.fakeReportStore.GetTopReferrers(ctx, siteID, start, end, limit, filters)
}

func (s *yearRecordingStore) GetTimeSeriesStats(ctx context.Context, siteID string, start, end time.Time, interval string, filters []database.DimensionFilter, tz ...string) ([]*database.DailyStat, error) {
	s.note(ctx, "series", start, end, 0)
	s.mu.Lock()
	s.intervals = append(s.intervals, interval)
	s.mu.Unlock()
	return s.fakeReportStore.GetTimeSeriesStats(ctx, siteID, start, end, interval, filters, tz...)
}

func (s *yearRecordingStore) GetSiteDataWindows(ctx context.Context, site *database.Site, now time.Time) (database.SiteDataWindows, error) {
	s.note(ctx, "window", time.Time{}, time.Time{}, 0)
	return s.fakeReportStore.GetSiteDataWindows(ctx, site, now)
}

func monthBucket(loc *time.Location, year int, m time.Month, visitors int) *database.DailyStat {
	return &database.DailyStat{Date: time.Date(year, m, 1, 0, 0, 0, 0, loc), Visitors: visitors}
}

var yearly2026 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// TestYearlySiteNumbersReadsTheYearInTheSitesTimezone: the year is 1 January 00:00 to 31 December's final microsecond
// in the SITE's timezone, visitors are one range read (no previous year is read at all), the lists are the year's own,
// and the month series is the dashboard's "month" interval over the same range.
func TestYearlySiteNumbersReadsTheYearInTheSitesTimezone(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatal(err)
	}
	site := &database.Site{ID: "site-1", Domain: "example.com", Timezone: "Europe/Brussels"}
	f := newFakeReportStore(t, loc, yearly2026)
	f.referrers = []*database.TopReferrer{{Referrer: "Google", Visitors: 9}, {Referrer: "Direct", Visitors: 4}, {Referrer: "a.example", Visitors: 2}, {Referrer: "b.example", Visitors: 1}}
	f.pages = []*database.TopPage{{Path: "/"}, {Path: "/a"}, {Path: "/b"}, {Path: "/c"}}
	f.series = []*database.DailyStat{monthBucket(loc, 2026, 3, 100), monthBucket(loc, 2026, 7, 300), monthBucket(loc, 2026, 12, 250)}
	f.windows = database.SiteDataWindows{database.SurfaceDashboard: {From: "2026-03-09", Through: "2026-12-31"}}
	store := newYearRecordingStore(f)

	got, err := yearlySiteNumbers(context.Background(), store, site, yearly2026, time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if got.Visitors != 17240 || got.Pageviews != 41860 {
		t.Errorf("the year's totals: %+v", got)
	}
	utc := func(y int, m time.Month, d, h int) time.Time { return time.Date(y, m, d, h, 0, 0, 0, time.UTC) }
	// Brussels is on CET (UTC+1) on both 1 January and 31 December.
	want := [2]time.Time{utc(2025, 12, 31, 23), utc(2026, 12, 31, 23).Add(-time.Microsecond)}
	for _, read := range []string{"stats", "pages", "referrers", "series"} {
		if len(store.ranges[read]) != 1 || !store.ranges[read][0][0].Equal(want[0]) || !store.ranges[read][0][1].Equal(want[1]) {
			t.Errorf("%s ranges %v, want one read of %v", read, store.ranges[read], want)
		}
	}
	if f.calls["prev stats"] != 0 {
		t.Errorf("no comparison with the year before: no previous read, got %v", f.calls)
	}
	if !reflect.DeepEqual(store.intervals, []string{"month"}) {
		t.Errorf("the series is the month interval: %v", store.intervals)
	}
	if store.limits["pages"] != yearlySummaryTopN || store.limits["referrers"] != yearlySummarySourceRows {
		t.Errorf("list limits %v, want the weekly's: three pages, ten stored referrer rows", store.limits)
	}
	if !reflect.DeepEqual(got.TopPages, []string{"/", "/a", "/b"}) {
		t.Errorf("pages: %v", got.TopPages)
	}
	if len(got.TopSources) != 4 || got.TopSources[0] != (jobs.YearlySource{Referrer: "Google", Visitors: 9}) {
		t.Errorf("sources as stored: %+v", got.TopSources)
	}
	if got.FirstDay == nil || got.FirstDay.Format("2006-01-02") != "2026-03-09" {
		t.Errorf("first day: %v", got.FirstDay)
	}
	if got.BusiestMonth == nil || got.BusiestMonth.Month.Format("2006-01-02") != "2026-07-01" || got.BusiestMonth.Visitors != 300 || got.AllVisitsInDecember {
		t.Errorf("busiest month: %+v december only %v", got.BusiestMonth, got.AllVisitsInDecember)
	}

	// A year with nothing measured still answers non-nil lists, and no facts.
	f.pages, f.referrers, f.series, f.windows = nil, nil, nil, database.SiteDataWindows{}
	got, err = yearlySiteNumbers(context.Background(), store, site, yearly2026, time.Now())
	if err != nil || got.TopPages == nil || got.TopSources == nil || got.FirstDay != nil || got.BusiestMonth != nil || got.AllVisitsInDecember {
		t.Errorf("empty lists, never nil, and no facts: %+v %v", got, err)
	}
}

// TestYearlySiteNumbersReadsAYearStillRunningUpToYesterday: before the year has ended in the site's timezone (a
// preview or a test send in December), every read ends with yesterday, the last closed day, because per-day state
// serves the open day only while its state is under a minute old (a busy site's month series was refused on
// production, 27-11-2026); once the year has ended there, the whole year is read; on 1 January itself, or before the
// year, nothing is read.
func TestYearlySiteNumbersReadsAYearStillRunningUpToYesterday(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatal(err)
	}
	site := &database.Site{ID: "site-1", Domain: "example.com", Timezone: "Europe/Brussels"}
	utc := func(y int, m time.Month, d, h, min int) time.Time { return time.Date(y, m, d, h, min, 0, 0, time.UTC) }
	start := utc(2025, 12, 31, 23, 0)
	for _, tc := range []struct {
		name  string
		now   time.Time
		end   time.Time // zero: no read at all
		reads int
	}{
		// 14 December 13:00 in Brussels: the year so far, to the end of 13 December there (23:00 UTC).
		{"mid-December", utc(2026, 12, 14, 12, 0), utc(2026, 12, 13, 23, 0).Add(-time.Microsecond), 1},
		// 31 December 23:30 in Brussels: still the year's last day there, so it ends with 30 December.
		{"the last evening", utc(2026, 12, 31, 22, 30), utc(2026, 12, 30, 23, 0).Add(-time.Microsecond), 1},
		// 1 January 00:30 in Brussels, still 31 December in UTC: the year has ended in the site's timezone.
		{"just after midnight", utc(2026, 12, 31, 23, 30), utc(2026, 12, 31, 23, 0).Add(-time.Microsecond), 1},
		// 31 December 2025 23:00 in Brussels: 2026 has not begun there.
		{"before the year", utc(2025, 12, 31, 22, 0), time.Time{}, 0},
		// 1 January 2026 11:00 in Brussels: the year has begun but no day of it has closed.
		{"1 January itself", utc(2026, 1, 1, 10, 0), time.Time{}, 0},
	} {
		f := newFakeReportStore(t, loc, yearly2026)
		store := newYearRecordingStore(f)
		got, err := yearlySiteNumbers(context.Background(), store, site, yearly2026, tc.now)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		for _, read := range []string{"stats", "pages", "referrers", "series"} {
			rs := store.ranges[read]
			if len(rs) != tc.reads {
				t.Errorf("%s: %s read %d times, want %d", tc.name, read, len(rs), tc.reads)
				continue
			}
			if tc.reads == 1 && (!rs[0][0].Equal(start) || !rs[0][1].Equal(tc.end)) {
				t.Errorf("%s: %s range %v, want %v to %v", tc.name, read, rs[0], start, tc.end)
			}
		}
		if tc.reads == 0 && (got.Visitors != 0 || got.TopPages == nil || got.TopSources == nil || got.FirstDay != nil || got.BusiestMonth != nil) {
			t.Errorf("%s: a year not begun is empty, with non-nil lists: %+v", tc.name, got)
		}
	}
}

// TestYearlySiteNumbersMarksEveryReadAsTheReportsConsumer: production routes a read only from a context marked as a
// consumer (WithCHConsumer); an unmarked read is never routed and, after the ingest cut, is refused. A hand-written
// store is never routed, so the only way to see the mark is to record it at each read.
func TestYearlySiteNumbersMarksEveryReadAsTheReportsConsumer(t *testing.T) {
	site := &database.Site{ID: "site-1", Domain: "example.com", Timezone: "UTC"}
	f := newFakeReportStore(t, time.UTC, yearly2026)
	f.series = []*database.DailyStat{monthBucket(time.UTC, 2026, 2, 5), monthBucket(time.UTC, 2026, 4, 6)}
	store := newYearRecordingStore(f)
	if _, err := yearlySiteNumbers(context.Background(), store, site, yearly2026, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, read := range []string{"stats", "pages", "referrers", "series", "window"} {
		marks := store.consumers[read]
		if len(marks) != 1 {
			t.Errorf("%s was read %d times, want once", read, len(marks))
		}
		for _, m := range marks {
			if m != CHReportsSurface {
				t.Errorf("%s was read with consumer %q, want %q", read, m, CHReportsSurface)
			}
		}
	}
}

// TestYearlySiteNumbersFailsOnAFailedRead: a read that fails fails the year, so the job records nothing and tries again.
func TestYearlySiteNumbersFailsOnAFailedRead(t *testing.T) {
	site := &database.Site{ID: "site-1", Domain: "example.com", Timezone: "UTC"}
	store := &failingSeriesStore{fakeReportStore: newFakeReportStore(t, time.UTC, yearly2026)}
	if _, err := yearlySiteNumbers(context.Background(), store, site, yearly2026, time.Now()); err == nil || !strings.Contains(err.Error(), "yearly summary months") {
		t.Errorf("a failed month series fails the year: %v", err)
	}
}

type failingSeriesStore struct{ *fakeReportStore }

func (s *failingSeriesStore) GetTimeSeriesStats(context.Context, string, time.Time, time.Time, string, []database.DimensionFilter, ...string) ([]*database.DailyStat, error) {
	return nil, context.DeadlineExceeded
}

func TestYearlyFirstDay(t *testing.T) {
	win := func(from string) database.SiteDataWindows {
		return database.SiteDataWindows{database.SurfaceDashboard: {From: from, Through: "2026-12-31"}}
	}
	for _, tc := range []struct {
		name string
		w    database.SiteDataWindows
		want string // "" for nil
	}{
		{"the data starts before the year", win("2025-06-02"), ""},
		{"the data starts on 1 January", win("2026-01-01"), ""},
		{"the data starts on 2 January", win("2026-01-02"), "2026-01-02"},
		{"the data starts mid-year", win("2026-11-04"), "2026-11-04"},
		{"the data starts on 31 December", win("2026-12-31"), "2026-12-31"},
		{"the data starts after the year", win("2027-01-01"), ""},
		{"no dashboard window", database.SiteDataWindows{}, ""},
		{"a nil window", database.SiteDataWindows{database.SurfaceDashboard: nil}, ""},
		{"an unreadable day", win("soon"), ""},
	} {
		got := yearlyFirstDay(tc.w, yearly2026)
		switch {
		case tc.want == "" && got != nil:
			t.Errorf("%s: %v, want none", tc.name, got)
		case tc.want != "" && (got == nil || got.Format("2006-01-02") != tc.want || got.Location() != time.UTC):
			t.Errorf("%s: %v, want %s", tc.name, got, tc.want)
		}
	}
}

func TestYearlyMonths(t *testing.T) {
	la, _ := time.LoadLocation("America/Los_Angeles")
	for _, tc := range []struct {
		name         string
		series       []*database.DailyStat
		loc          *time.Location
		wantMonth    string // "" for no busiest month
		wantVisitors int64
		wantDec      bool
	}{
		{"no months", nil, time.UTC, "", 0, false},
		{"one month alone: no busiest month", []*database.DailyStat{monthBucket(time.UTC, 2026, 5, 90)}, time.UTC, "", 0, false},
		{"a single December", []*database.DailyStat{monthBucket(time.UTC, 2026, 12, 90)}, time.UTC, "", 0, true},
		{"December and a zero month", []*database.DailyStat{monthBucket(time.UTC, 2026, 3, 0), monthBucket(time.UTC, 2026, 12, 90)}, time.UTC, "", 0, true},
		{"December and November", []*database.DailyStat{monthBucket(time.UTC, 2026, 11, 40), monthBucket(time.UTC, 2026, 12, 90)}, time.UTC, "2026-12-01", 90, false},
		{"the largest of three", []*database.DailyStat{monthBucket(time.UTC, 2026, 1, 10), monthBucket(time.UTC, 2026, 6, 70), monthBucket(time.UTC, 2026, 9, 30)}, time.UTC, "2026-06-01", 70, false},
		{"a tie goes to the earlier month", []*database.DailyStat{monthBucket(time.UTC, 2026, 8, 50), monthBucket(time.UTC, 2026, 2, 50), monthBucket(time.UTC, 2026, 5, 20)}, time.UTC, "2026-02-01", 50, false},
		{"a bucket of another year is ignored", []*database.DailyStat{monthBucket(time.UTC, 2025, 12, 999), monthBucket(time.UTC, 2026, 4, 5), monthBucket(time.UTC, 2027, 1, 999)}, time.UTC, "", 0, false},
		{"negative and nil rows are ignored", []*database.DailyStat{nil, monthBucket(time.UTC, 2026, 4, -3), monthBucket(time.UTC, 2026, 5, 5)}, time.UTC, "", 0, false},
		// A west-of-UTC site's bucket is its own local midnight: read in the site's zone, it is still that month.
		{"a far-west site's December bucket", []*database.DailyStat{monthBucket(la, 2026, 12, 7)}, la, "", 0, true},
		{"a far-west site's busiest month", []*database.DailyStat{monthBucket(la, 2026, 1, 7), monthBucket(la, 2026, 10, 8)}, la, "2026-10-01", 8, false},
	} {
		got, dec := yearlyMonths(tc.series, yearly2026, tc.loc)
		switch {
		case tc.wantMonth == "" && got != nil:
			t.Errorf("%s: busiest %+v, want none", tc.name, got)
		case tc.wantMonth != "" && (got == nil || got.Month.Format("2006-01-02") != tc.wantMonth || got.Visitors != tc.wantVisitors || got.Month.Location() != time.UTC):
			t.Errorf("%s: busiest %+v, want %s with %d", tc.name, got, tc.wantMonth, tc.wantVisitors)
		}
		if dec != tc.wantDec {
			t.Errorf("%s: december only %v, want %v", tc.name, dec, tc.wantDec)
		}
	}
}
