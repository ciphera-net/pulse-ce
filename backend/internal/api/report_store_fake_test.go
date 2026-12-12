package api

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// The fake report store and the date helpers the report payload's tests and the summaries' tests share: moved out of
// reports_test.go on 07-12-2026, because the growth reports' tests belong to the paid editions (Community Edition
// plan, D12) and the summaries' tests to every build.

func day(t *testing.T, s string) time.Time {
	t.Helper()
	d, err := parseCivilDay(s)
	if err != nil {
		t.Fatalf("parse %s: %v", s, err)
	}
	return d
}

// reportNow is 28 September 2026, 14:02 in Brussels: the moment the approved mock was frozen.
func reportNow(t *testing.T) (time.Time, *time.Location) {
	loc := mustLoc(t, "Europe/Brussels")
	return time.Date(2026, 9, 28, 14, 2, 0, 0, loc), loc
}

// ── The payload over a fake store ──

type fakeReportStore struct {
	mu        sync.Mutex
	calls     map[string]int
	cur, prev *database.Stats
	goalsCur  []*database.GoalCountStat
	goalsPrev []*database.GoalCountStat
	series    []*database.DailyStat
	windows   database.SiteDataWindows
	coverage  *database.ImportCoverage
	channels  []*database.ChannelStat
	referrers []*database.TopReferrer
	pages     []*database.TopPage
	countries []*database.CountryStat
	devices   []*database.DeviceStat
	curStart  time.Time
	// curEnds is the end instant each current-range read was asked for ("stats", "goals").
	curEnds map[string]time.Time
}

func (f *fakeReportStore) curEnd(name string, end time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.curEnds == nil {
		f.curEnds = map[string]time.Time{}
	}
	f.curEnds[name] = end
}

func (f *fakeReportStore) hit(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls == nil {
		f.calls = map[string]int{}
	}
	f.calls[name]++
}

func (f *fakeReportStore) GetSiteDataWindows(context.Context, *database.Site, time.Time) (database.SiteDataWindows, error) {
	f.hit("windows")
	return f.windows, nil
}
func (f *fakeReportStore) LoadImportScope(_ context.Context, site *database.Site) (*database.ImportScope, error) {
	f.hit("scope")
	return &database.ImportScope{SiteID: site.ID, Timezone: site.Timezone, Coverage: f.coverage}, nil
}
func (f *fakeReportStore) GetStatsForDateRange(_ context.Context, _ string, start, end time.Time, _ string) (*database.Stats, error) {
	if start.Equal(f.curStart) {
		f.hit("stats")
		f.curEnd("stats", end)
		return f.cur, nil
	}
	f.hit("prev stats")
	return f.prev, nil
}
func (f *fakeReportStore) GetGoalCounts(_ context.Context, _ string, start, end time.Time, _ int, _ []database.DimensionFilter) ([]*database.GoalCountStat, error) {
	if start.Equal(f.curStart) {
		f.hit("goals")
		f.curEnd("goals", end)
		return f.goalsCur, nil
	}
	f.hit("prev goals")
	return f.goalsPrev, nil
}
func (f *fakeReportStore) GetTimeSeriesStats(_ context.Context, _ string, _, _ time.Time, interval string, _ []database.DimensionFilter, _ ...string) ([]*database.DailyStat, error) {
	f.hit("series:" + interval)
	return f.series, nil
}
func (f *fakeReportStore) GetChannelStats(context.Context, string, time.Time, time.Time, []database.DimensionFilter) ([]*database.ChannelStat, error) {
	f.hit("channels")
	return f.channels, nil
}
func (f *fakeReportStore) GetTopReferrers(context.Context, string, time.Time, time.Time, int, []database.DimensionFilter) ([]*database.TopReferrer, error) {
	f.hit("referrers")
	return f.referrers, nil
}
func (f *fakeReportStore) GetTopPages(context.Context, string, time.Time, time.Time, int, []database.DimensionFilter) ([]*database.TopPage, error) {
	f.hit("pages")
	return f.pages, nil
}
func (f *fakeReportStore) GetCountryStats(context.Context, string, time.Time, time.Time, int, []database.DimensionFilter, bool) ([]*database.CountryStat, error) {
	f.hit("countries")
	return f.countries, nil
}
func (f *fakeReportStore) GetDeviceStats(context.Context, string, time.Time, time.Time, int, []database.DimensionFilter) ([]*database.DeviceStat, error) {
	f.hit("devices")
	return f.devices, nil
}

func sptr(s string) *string { return &s }

func newFakeReportStore(t *testing.T, loc *time.Location, from time.Time) *fakeReportStore {
	f := &fakeReportStore{
		cur:  &database.Stats{Visitors: 17240, Visits: 20000, Pageviews: 41860, BounceRate: fptr(41.23), AvgDuration: fptr(65.44)},
		prev: &database.Stats{Visitors: 12493, Visits: 15000, Pageviews: 29688, BounceRate: fptr(45.0)},
		goalsCur: []*database.GoalCountStat{
			{EventName: "download", Count: 900, Visitors: 500},
			{EventName: "signup", Count: 486, Visitors: 400, DisplayName: sptr("Signups")},
			{EventName: "newsletter", Count: 20, Visitors: 20, DisplayName: sptr("Newsletter")},
		},
		goalsPrev: []*database.GoalCountStat{{EventName: "signup", Count: 320, Visitors: 300, DisplayName: sptr("Signups")}},
		windows:   database.SiteDataWindows{database.SurfaceDashboard: {From: "2025-11-01", Through: "2026-09-28"}},
		coverage:  &database.ImportCoverage{ImportID: "imp", Source: "matomo", RangeStart: "2025-11-01", Through: "2026-02-28"},
		channels: []*database.ChannelStat{
			{Channel: "Organic Search", Visitors: 7070}, {Channel: "Direct", Visitors: 4480}, {Channel: "Referral", Visitors: 3100},
			{Channel: "Social", Visitors: 1900}, {Channel: "Email", Visitors: 690}, {Channel: "Paid", Visitors: 10},
		},
		referrers: []*database.TopReferrer{{Referrer: "google.com", Visitors: 6120}, {Referrer: "Direct", Visitors: 4480}},
		pages:     []*database.TopPage{{Path: "/", Visitors: 9860}, {Path: "/pulse", Visitors: 4920}},
		countries: []*database.CountryStat{{Country: "DE", Visitors: 2980}, {Country: "US", Visitors: 2760}, {Country: "Unknown", Visitors: 12}},
		devices:   []*database.DeviceStat{{Device: "desktop", Visitors: 12068}, {Device: "mobile", Visitors: 5172}},
	}
	f.curStart, _ = reportInstants(from, from, loc)
	// Twelve monthly buckets, October 2025 to September 2026, in site-local wall clock.
	for i := 0; i < 12; i++ {
		f.series = append(f.series, &database.DailyStat{Date: time.Date(2025, 10+time.Month(i), 1, 0, 0, 0, 0, loc), Visitors: 1000 + i*100})
	}
	return f
}
