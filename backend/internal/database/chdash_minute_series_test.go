package database_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// ══════════════════════════════════════════════════════════════════════════
// PUL-16 Phase 2 — the ClickHouse statement's minute series.
// ══════════════════════════════════════════════════════════════════════════
//
// The live ?minutes=N view and the first three hours of a site-local Today ask the dashboard for
// minute buckets; before the statement had a minute arm both ran the Postgres per-card fan-out.
// The oracle is the same as every other TestCHDashboard* case — the real per-card Client methods
// (p224vCompareEverything), here at interval "minute", whose series is GetTimeSeriesStats' own
// minute branch, the only Postgres implementation of that grain.
//
// 🔴 Every window here is in the PAST. A window ending in the future makes the series grid end at
// "now", before the window starts, so both engines return an empty series and the comparison
// passes without comparing anything.

// minuteWindow is [start, end] for a closed minute-grain window in Europe/Brussels.
func minuteWindow(y int, m time.Month, d, h, min int, length time.Duration) (time.Time, time.Time) {
	start := time.Date(y, m, d, h, min, 0, 0, rrLoc)
	return start, start.Add(length)
}

// chBuildMinute is chBuildExplicit at interval "minute".
func chBuildMinute(t *testing.T, siteID string, start, end time.Time) *database.TodayDashboard {
	t.Helper()
	cc := chClient(t)
	dash := chBuildExplicit(t, cc, siteID, start, end, "minute", 10, false)
	if dash.SeriesMinute == nil {
		t.Fatal("a minute-interval build carried no minute series")
	}
	return dash
}

// TestCHDashboardMinuteSeriesEquivalence covers the live view's own shape: a 30-minute window with
// a visit spanning three minutes, two sessions in the same minute, a bounce, a legacy
// (duration-only) page, scroll depth and visible time, a custom event (never a series pageview),
// and empty minutes on both sides of the traffic.
func TestCHDashboardMinuteSeriesEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	ctx := context.Background()
	start, end := minuteWindow(2026, time.September, 15, 14, 0, 30*time.Minute)
	at := func(min, sec int) time.Time {
		return start.Add(time.Duration(min)*time.Minute + time.Duration(sec)*time.Second)
	}

	seeds := []rrEvent{
		{sessionID: "min-s1", visitorID: "min-v1", path: "/a", country: "BE", browser: "Chrome", ts: at(5, 10), engagedDuration: rrF64(20), scrollDepth: rrF64(40)},
		{sessionID: "min-s1", visitorID: "min-v1", path: "/b", country: "BE", browser: "Chrome", ts: at(6, 5), engagedDuration: rrF64(45), scrollDepth: rrF64(90)},
		{sessionID: "min-s1", visitorID: "min-v1", path: "/c", country: "BE", browser: "Chrome", ts: at(7, 50)},
		{sessionID: "min-s1", visitorID: "min-v1", eventName: "signup", path: "/c", ts: at(7, 55)},
		{sessionID: "min-s2", visitorID: "min-v2", path: "/a", country: "FR", browser: "Firefox", ts: at(5, 40), duration: rrF64(30)},
		{sessionID: "min-s3", visitorID: "min-v3", path: "/d", country: "DE", browser: "Safari", ts: at(12, 0), engagedDuration: rrF64(8), visibleDuration: rrF64(9)},
		{sessionID: "min-s3", visitorID: "min-v3", path: "/e", country: "DE", browser: "Safari", ts: at(12, 30), engagedDuration: rrF64(3)},
		{sessionID: "min-s4", visitorID: "min-v4", path: "/a", country: "NL", ts: at(29, 59)},
	}
	for _, e := range seeds {
		rrSeedEvent(t, c, siteID, e)
	}
	chLoadSiteFixture(t, c, chRawConn(t), siteID)

	dash := chBuildMinute(t, siteID, start, end)
	if got := len(dash.DailyStats); got != 31 {
		t.Errorf("minute buckets = %d, want 31 (14:00 to 14:30 inclusive)", got)
	}
	p224vCompareEverything(t, ctx, c, siteID, start, end, rrTZ, "minute", 10, 250, 100, false, dash)
}

// TestCHDashboardMinuteSeriesFallBackDST runs a window across Brussels' 2025 fall-back night
// (26-10-2025, 03:00 CEST -> 02:00 CET). The two engines DIFFER here by design (the minute arm's
// own comment): ClickHouse walks real minutes, so 02:00 CEST .. 03:30 CET is 151 buckets and the
// repeated 02:20 is two buckets with two different offsets; Postgres walks the wall clock (91
// buckets) and merges them. This pins the ClickHouse semantics, then requires every minute
// outside the repeated hour to agree with Postgres exactly.
func TestCHDashboardMinuteSeriesFallBackDST(t *testing.T) {
	c, siteID := rrSetupIn(t, rrDefaultTZ)
	ctx := context.Background()
	utc := func(h, m int) time.Time { return time.Date(2025, time.October, 26, h, m, 0, 0, time.UTC) }
	start, end := utc(0, 0), utc(2, 30)      // 02:00 CEST .. 03:30 CET
	ensureVisitorEquivPartition(t, c, start) // the fixture's partitions start at 2026-08

	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "fb-cest", visitorID: "fb-v1", path: "/x", ts: utc(0, 20), engagedDuration: rrF64(5)}) // 02:20 CEST
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "fb-cet", visitorID: "fb-v2", path: "/y", ts: utc(1, 20), engagedDuration: rrF64(7)})  // 02:20 CET
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "fb-cet", visitorID: "fb-v2", path: "/z", ts: utc(1, 21), engagedDuration: rrF64(11)}) // 02:21 CET
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "fb-late", visitorID: "fb-v3", path: "/x", ts: utc(2, 10), engagedDuration: rrF64(2)}) // 03:10 CET
	chLoadSiteFixture(t, c, chRawConn(t), siteID)

	dash := chBuildMinute(t, siteID, start, end)
	minuteSeriesRealMinutes(t, dash.DailyStats, start, 151)
	for _, want := range []struct {
		at       time.Time
		offset   string
		visitors int
	}{{utc(0, 20), "+0200", 1}, {utc(1, 20), "+0100", 1}, {utc(1, 21), "+0100", 1}} {
		got := dash.DailyStats[int(want.at.Sub(start)/time.Minute)]
		if got.Visitors != want.visitors || got.Date.Format("-0700") != want.offset {
			t.Errorf("bucket %s: visitors=%d date=%s, want visitors=%d at offset %s", want.at.Format(time.RFC3339), got.Visitors, got.Date.Format(time.RFC3339), want.visitors, want.offset)
		}
	}

	pg, err := c.GetTimeSeriesStats(ctx, siteID, start, end, "minute", nil, rrTZ)
	if err != nil {
		t.Fatalf("GetTimeSeriesStats: %v", err)
	}
	minuteSeriesAgreeOutsideHour(t, dash.DailyStats, pg, start, 2)
}

// TestCHDashboardMinuteSeriesSpringForwardDST is the spring-forward twin (29-03-2026, 02:00 CET ->
// 03:00 CEST): 01:30 CET .. 03:30 CEST is 61 real minutes on ClickHouse; Postgres adds the 60
// wall-clock minutes 02:00-02:59 that no instant maps to.
func TestCHDashboardMinuteSeriesSpringForwardDST(t *testing.T) {
	c, siteID := rrSetupIn(t, rrDefaultTZ)
	ctx := context.Background()
	utc := func(h, m int) time.Time { return time.Date(2026, time.March, 29, h, m, 0, 0, time.UTC) }
	start, end := utc(0, 30), utc(1, 30) // 01:30 CET .. 03:30 CEST
	ensureVisitorEquivPartition(t, c, start)

	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "sf-1", visitorID: "sf-v1", path: "/x", ts: utc(0, 45), engagedDuration: rrF64(4)}) // 01:45 CET
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "sf-1", visitorID: "sf-v1", path: "/y", ts: utc(1, 5), engagedDuration: rrF64(6)})  // 03:05 CEST
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "sf-2", visitorID: "sf-v2", path: "/x", ts: utc(1, 29), engagedDuration: rrF64(1)}) // 03:29 CEST
	chLoadSiteFixture(t, c, chRawConn(t), siteID)

	dash := chBuildMinute(t, siteID, start, end)
	minuteSeriesRealMinutes(t, dash.DailyStats, start, 61)

	pg, err := c.GetTimeSeriesStats(ctx, siteID, start, end, "minute", nil, rrTZ)
	if err != nil {
		t.Fatalf("GetTimeSeriesStats: %v", err)
	}
	minuteSeriesAgreeOutsideHour(t, dash.DailyStats, pg, start, 2)
}

// minuteSeriesRealMinutes requires n buckets, one real minute apart from start, each placed in the
// site's zone.
func minuteSeriesRealMinutes(t *testing.T, got []*database.DailyStat, start time.Time, n int) {
	t.Helper()
	seriesRealSteps(t, got, start, time.Minute, n)
}

// seriesRealSteps requires n buckets, one real step apart from start, each placed in the site's zone.
func seriesRealSteps(t *testing.T, got []*database.DailyStat, start time.Time, step time.Duration, n int) {
	t.Helper()
	if len(got) != n {
		t.Fatalf("buckets = %d, want %d real steps of %s", len(got), n, step)
	}
	for i, g := range got {
		if want := start.Add(time.Duration(i) * step); !g.Date.Equal(want) {
			t.Errorf("bucket[%d] = %s, want %s", i, g.Date.Format(time.RFC3339), want.Format(time.RFC3339))
		}
		if g.Date.Location().String() != rrTZ {
			t.Errorf("bucket[%d] is in %s, want the site's zone", i, g.Date.Location())
		}
	}
}

// minuteSeriesAgreeOutsideHour compares every Postgres bucket whose WALL-CLOCK label is outside
// skipHour (the repeated or skipped hour of a DST night) with the ClickHouse bucket at the same
// instant, on every field. Postgres generates its grid on the wall clock from start's local
// minute, so bucket i is labelled start's wall clock + i minutes; the label, not the bucket's
// Date, decides what to skip — rebindWallClock resolves a skipped label (02:05 on a
// spring-forward night) to some other real minute (03:05), which is the oracle's own defect.
func minuteSeriesAgreeOutsideHour(t *testing.T, ch, pg []*database.DailyStat, start time.Time, skipHour int) {
	t.Helper()
	seriesAgreeOutsideWallLabels(t, ch, pg, start, time.Minute, func(label time.Time) bool { return label.Hour() == skipHour })
}

// seriesAgreeOutsideWallLabels is minuteSeriesAgreeOutsideHour for any step: Postgres bucket i is
// labelled start's wall clock + i steps, and a bucket whose label skip reports true is not compared.
func seriesAgreeOutsideWallLabels(t *testing.T, ch, pg []*database.DailyStat, start time.Time, step time.Duration, skip func(label time.Time) bool) {
	t.Helper()
	byInstant := make(map[int64]*database.DailyStat, len(ch))
	for _, g := range ch {
		byInstant[g.Date.UnixNano()] = g
	}
	ws := start.In(rrLoc)
	wallStart := time.Date(ws.Year(), ws.Month(), ws.Day(), ws.Hour(), ws.Minute(), 0, 0, time.UTC)
	compared := 0
	for i, w := range pg {
		if skip(wallStart.Add(time.Duration(i) * step)) {
			continue
		}
		g, ok := byInstant[w.Date.UnixNano()]
		if !ok {
			t.Errorf("Postgres bucket %s has no ClickHouse bucket", w.Date.Format(time.RFC3339))
			continue
		}
		minuteSeriesEqual(t, []*database.DailyStat{g}, []*database.DailyStat{w})
		compared++
	}
	if compared == 0 {
		t.Fatal("no bucket compared outside the DST hour")
	}
}

// TestCHDashboardMinuteSeriesFilteredEquivalence pins the filtered build's minute series against
// GetTimeSeriesStats(minute, filters): a page filter keeps the matching rows only, before the visit
// marks, on both engines.
func TestCHDashboardMinuteSeriesFilteredEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	ctx := context.Background()
	start, end := minuteWindow(2026, time.September, 16, 9, 0, 20*time.Minute)
	at := func(min, sec int) time.Time {
		return start.Add(time.Duration(min)*time.Minute + time.Duration(sec)*time.Second)
	}

	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "mf-1", visitorID: "mf-v1", path: "/pricing", ts: at(2, 0), engagedDuration: rrF64(12)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "mf-1", visitorID: "mf-v1", path: "/docs", ts: at(2, 40), engagedDuration: rrF64(30)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "mf-1", visitorID: "mf-v1", path: "/pricing", ts: at(4, 10), engagedDuration: rrF64(9)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "mf-2", visitorID: "mf-v2", path: "/pricing", ts: at(4, 20)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "mf-3", visitorID: "mf-v3", path: "/docs", ts: at(15, 0), engagedDuration: rrF64(3)})
	chLoadSiteFixture(t, c, chRawConn(t), siteID)

	filters := []database.DimensionFilter{{Dimension: "page", Operator: "is", Values: []string{"/pricing"}}}
	dash := chBuildExplicitFiltered(t, chClient(t), siteID, start, end, "minute", 10, false, filters)
	want, err := c.GetTimeSeriesStats(ctx, siteID, start, end, "minute", filters, rrTZ)
	if err != nil {
		t.Fatalf("GetTimeSeriesStats: %v", err)
	}
	minuteSeriesEqual(t, dash.DailyStats, want)
	minuteSeriesEqual(t, dash.SeriesMinute, want)
}

// TestCHDashboardMinuteSeriesOnlyWhenAsked pins the cost side: an hour or day build never runs the
// minute arm (no 'series_minute' in its statement, nil SeriesMinute), and MinuteSeries alone, with
// an hour interval, adds the minute card without changing DailyStats' grain.
func TestCHDashboardMinuteSeriesOnlyWhenAsked(t *testing.T) {
	if strings.Contains(database.TodaySinglePassClickHouseSQL, "series_minute") {
		t.Error("the default (hour/day) statement carries the minute arm")
	}
	if !strings.Contains(database.TodaySinglePassClickHouseMinuteSQL, "series_minute") {
		t.Error("the minute statement has no minute arm")
	}
	if strings.Contains(database.BuildTodaySinglePassClickHouseFinalQueryOpts("1", false), "series_minute") {
		t.Error("a filtered build not asking for minutes carries the minute arm")
	}

	c, siteID := rrSetup(t)
	start, end := minuteWindow(2026, time.September, 17, 10, 0, 2*time.Hour)
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "oa-1", visitorID: "oa-v1", path: "/a", ts: start.Add(5 * time.Minute)})
	chLoadSiteFixture(t, c, chRawConn(t), siteID)
	cc := chClient(t)

	hour := chBuildExplicit(t, cc, siteID, start, end, "hour", 10, false)
	if hour.SeriesMinute != nil {
		t.Errorf("an hour build carried %d minute rows", len(hour.SeriesMinute))
	}

	in := database.TodaySinglePassInput{
		SiteID: siteID, StartDate: start, EndDate: end, Timezone: rrTZ, Loc: rrLoc,
		SeriesEnd: end, Interval: "hour", Limit: 10, CountryLimit: 250, GoalsLimit: 100, MinuteSeries: true,
	}
	both, err := cc.GetDashboardCH(context.Background(), in, time.Now(), time.Second)
	if err != nil {
		t.Fatalf("GetDashboardCH: %v", err)
	}
	if got := len(both.SeriesMinute); got != 121 {
		t.Errorf("MinuteSeries on an hour build: %d minute rows, want 121", got)
	}
	if len(both.DailyStats) != len(hour.DailyStats) {
		t.Errorf("MinuteSeries changed DailyStats' grain: %d rows, want the hour build's %d", len(both.DailyStats), len(hour.DailyStats))
	}
}

func minuteSeriesEqual(t *testing.T, got, want []*database.DailyStat) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("minute series: %d buckets on ClickHouse, %d on Postgres", len(got), len(want))
	}
	for i := range want {
		g, w := got[i], want[i]
		if !g.Date.Equal(w.Date) || g.Pageviews != w.Pageviews || g.Visitors != w.Visitors {
			t.Errorf("minute[%d]: ch=%+v pg=%+v", i, g, w)
		}
		if (g.Visits == nil) != (w.Visits == nil) || (g.Visits != nil && *g.Visits != *w.Visits) {
			t.Errorf("minute[%d].visits: ch=%v pg=%v", i, g.Visits, w.Visits)
		}
		p224vExactFloats(t, fmt.Sprintf("minute[%d].bounce_rate", i), g.BounceRate, w.BounceRate)
		p224vFloatsClose(t, fmt.Sprintf("minute[%d].avg_duration", i), g.AvgDuration, w.AvgDuration)
		p224vFloatsClose(t, fmt.Sprintf("minute[%d].avg_scroll_depth", i), g.AvgScrollDepth, w.AvgScrollDepth)
		p224vFloatsClose(t, fmt.Sprintf("minute[%d].avg_visible_duration", i), g.AvgVisibleDuration, w.AvgVisibleDuration)
	}
}
