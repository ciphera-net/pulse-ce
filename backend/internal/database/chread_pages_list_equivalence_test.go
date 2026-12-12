package database_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chfilter"
	"github.com/ciphera/pulse-backend/internal/database"
)

// The Pages list's two reads on ClickHouse (pages_list_ch_sql.go): the hours of a one-day range
// sum to each table row's pageviews and land in the site-local hour, and the scroll breakdown
// equals the dashboard's own scroll_depth under the matching filters, value by value.

func pagesListInput(siteID string, start, end time.Time) database.TodaySinglePassInput {
	return database.TodaySinglePassInput{
		SiteID: siteID, StartDate: start, EndDate: end, Timezone: rrTZ, Loc: rrLoc,
		SeriesEnd: end, Limit: 100, CountryLimit: 250, GoalsLimit: 100,
	}
}

func compileForTest(t *testing.T, filters []database.DimensionFilter) (string, []any) {
	t.Helper()
	if len(filters) == 0 {
		return "", nil
	}
	w, a, _, err := chfilter.Compile(filters, rrTZ)
	if err != nil {
		t.Fatalf("chfilter.Compile: %v", err)
	}
	return w, a
}

func pageHoursCH(t *testing.T, cc *chdash.Client, siteID string, start, end time.Time, filters []database.DimensionFilter, rows []*database.PageTableRow) {
	t.Helper()
	where, args := compileForTest(t, filters)
	paths := make([]string, len(rows))
	for i, r := range rows {
		paths[i] = r.Path
	}
	points, err := cc.GetPageHoursCH(context.Background(), pagesListInput(siteID, start, end), time.Now(), time.Second, where, args, paths)
	if err != nil {
		t.Fatalf("GetPageHoursCH: %v", err)
	}
	if err := database.AttachPageHours(rows, points); err != nil {
		t.Fatalf("AttachPageHours: %v", err)
	}
}

// TestCHPageHoursEquivalence seeds Brussels' 2025 fall-back day (25 hours: local 02:xx happens
// twice) with pageviews on several paths and hours, one just after local midnight and one just
// before the next, plus rows the day must not count (the minute before and after it, a custom
// event), then reads the table and its hours unfiltered and under a country filter. Every row's
// hours sum to its pageviews; each seeded hour holds its count, the repeated hour both of its
// pageviews.
//
// MUTATION CHECK: drop `event_name = 'pageview'` from PageHoursClickHouseSQL → /a's hours sum to
// one more than its pageviews; drop toTimeZone's zone → the midnight pageviews move hours.
func TestCHPageHoursEquivalence(t *testing.T) {
	c, siteID := rrSetupIn(t, rrDefaultTZ)
	cc := chClient(t)
	day := bruDate(2025, time.October, 26)
	end := day.AddDate(0, 0, 1).Add(-time.Microsecond)
	ensureVisitorEquivPartition(t, c, day)
	ensureVisitorEquivPartition(t, c, day.AddDate(0, 0, -1))

	seed := func(session, path, country string, ts time.Time, event string) {
		rrSeedEvent(t, c, siteID, rrEvent{sessionID: session, visitorID: session + "-v", eventName: event, path: path, country: country, ts: ts})
	}
	seed("h-mid", "/a", "BE", day.Add(30*time.Second), "")                                   // 00:00:30 → hour 0
	seed("h-late", "/a", "BE", day.AddDate(0, 0, 1).Add(-30*time.Second), "")                // 23:59:30 → hour 23
	seed("h-cest", "/a", "FR", time.Date(2025, time.October, 26, 0, 15, 0, 0, time.UTC), "") // 02:15 CEST → hour 2
	seed("h-cet", "/a", "BE", time.Date(2025, time.October, 26, 1, 15, 0, 0, time.UTC), "")  // 02:15 CET → hour 2
	seed("h-goal", "/a", "BE", day.Add(5*time.Hour), "signup")                               // custom event: nowhere
	seed("h-before", "/a", "BE", day.Add(-30*time.Second), "")                               // previous day
	seed("h-after", "/a", "BE", day.AddDate(0, 0, 1).Add(30*time.Second), "")                // next day
	// Wall-clock times, never an offset from midnight: this day is 25 hours long, so ten hours after
	// its midnight is 09:00 on the clock (the first run of this test seeded that and asked for hour 10).
	wall := func(hour, minute int) time.Time { return time.Date(2025, time.October, 26, hour, minute, 0, 0, rrLoc) }
	for i := 0; i < 3; i++ {
		seed(fmt.Sprintf("h-b%d", i), "/b", []string{"BE", "FR", "BE"}[i], wall(10, i), "") // hour 10
	}
	seed("h-c", "/c", "DE", wall(13, 59), "") // hour 13
	chLoadSiteFixture(t, c, chRawConn(t), siteID)

	cases := []struct {
		label   string
		filters []database.DimensionFilter
		want    map[string]map[int]int64
	}{
		{"unfiltered", nil, map[string]map[int]int64{
			"/a": {0: 1, 2: 2, 23: 1},
			"/b": {10: 3},
			"/c": {13: 1},
		}},
		{"country BE", []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}}, map[string]map[int]int64{
			"/a": {0: 1, 2: 1, 23: 1},
			"/b": {10: 2},
		}},
	}
	for _, tc := range cases {
		rows := pagesTableCH(t, cc, siteID, day, end, 100, tc.filters)
		if len(rows) != len(tc.want) {
			t.Fatalf("%s: %d table rows, want %d (%s)", tc.label, len(rows), len(tc.want), pagesTableDump(rows))
		}
		pageHoursCH(t, cc, siteID, day, end, tc.filters, rows)
		for _, r := range rows {
			if len(r.Hours) != 24 {
				t.Fatalf("%s %s: %d hours, want 24", tc.label, r.Path, len(r.Hours))
			}
			var sum int64
			for h, v := range r.Hours {
				sum += v
				if want := tc.want[r.Path][h]; v != want {
					t.Errorf("%s %s hour %d = %d, want %d (%v)", tc.label, r.Path, h, v, want, r.Hours)
				}
			}
			if sum != r.Pageviews {
				t.Errorf("%s %s: hours sum to %d, pageviews %d", tc.label, r.Path, sum, r.Pageviews)
			}
		}
	}

	// A two-day range is not a one-day range: the handler attaches no hours to it.
	if database.IsOneLocalDay(day, end.AddDate(0, 0, 1), rrLoc) {
		t.Error("a two-day range judged one day")
	}
	if !database.IsOneLocalDay(day, end, rrLoc) {
		t.Error("the 25-hour fall-back day judged two days")
	}
}

// pageScrollFixture seeds one Brussels day of scroll beacons on /p (hand-countable), /q (another
// page, never in /p's answers) and /many (22 countries, for the row limit). On /p:
//
//   - s1 mobile, google, BE: 30 then 80 five minutes later — one visit, 80.
//   - s2 desktop, no referrer, no country: 100, then 20 an hour later — two visits.
//   - s3 mobile, bing, FR: 55 on /p, 90 on /q a minute later — /p's visit is 55.
//   - s4 desktop, BE: 40 from google, then 95 ten minutes later with no referrer — one visit for
//     every visit (95), but under `referrer is google` only the first row, a visit of 40.
//   - s7 mobile, BE: google 30, no referrer 60 twenty minutes later, google 70 twenty minutes after
//     that — one visit for every visit, two visits under `referrer is google` (40 minutes apart).
//   - s5 desktop: a pageview without a scroll beacon — in no distribution.
func pageScrollFixture(t *testing.T, c *database.Client, siteID string, day time.Time) {
	t.Helper()
	ev := func(session, path, device, referrer, country string, at time.Duration, scroll *float64) {
		rrSeedEvent(t, c, siteID, rrEvent{sessionID: session, visitorID: session + "-v", path: path, deviceType: device,
			referrer: referrer, country: country, ts: day.Add(at), scrollDepth: scroll})
	}
	h := time.Hour
	m := time.Minute
	ev("s1", "/p", "mobile", "google", "BE", 10*h, rrF64(30))
	ev("s1", "/p", "mobile", "google", "BE", 10*h+5*m, rrF64(80))
	ev("s2", "/p", "desktop", "", "", 11*h, rrF64(100))
	ev("s2", "/p", "desktop", "", "", 12*h, rrF64(20))
	ev("s3", "/p", "mobile", "bing", "FR", 13*h, rrF64(55))
	ev("s3", "/q", "mobile", "bing", "FR", 13*h+m, rrF64(90))
	ev("s4", "/p", "desktop", "google", "BE", 14*h, rrF64(40))
	ev("s4", "/p", "desktop", "", "BE", 14*h+10*m, rrF64(95))
	ev("s7", "/p", "mobile", "google", "BE", 15*h, rrF64(30))
	ev("s7", "/p", "mobile", "", "BE", 15*h+20*m, rrF64(60))
	ev("s7", "/p", "mobile", "google", "BE", 15*h+40*m, rrF64(70))
	ev("s5", "/p", "desktop", "", "BE", 16*h, nil)
	for i := 0; i < 3; i++ {
		ev(fmt.Sprintf("m-be%d", i), "/many", "desktop", "", "BE", 17*h+time.Duration(i)*m, rrF64(50))
	}
	for i := 1; i <= 21; i++ {
		ev(fmt.Sprintf("m-c%02d", i), "/many", "desktop", "", fmt.Sprintf("C%02d", i), 18*h+time.Duration(i)*m, rrF64(float64(10*(i%10))))
	}
}

func pageScrollCH(t *testing.T, cc *chdash.Client, siteID string, start, end time.Time, filters []database.DimensionFilter, path, by string) *database.PageScrollBreakdown {
	t.Helper()
	all := append(append([]database.DimensionFilter{}, filters...), database.DimensionFilter{Dimension: "page", Operator: "is", Values: []string{path}})
	where, args := compileForTest(t, all)
	out, err := cc.GetPageScrollCH(context.Background(), pagesListInput(siteID, start, end), time.Now(), time.Second, where, args, by, database.PageScrollRowLimit)
	if err != nil {
		t.Fatalf("GetPageScrollCH(%s, by=%s): %v", path, by, err)
	}
	return out
}

// dashboardScroll is the dashboard build's scroll_depth under filters (GetDashboardCHFiltered,
// the dashboard's own filtered build).
func dashboardScroll(t *testing.T, cc *chdash.Client, siteID string, start, end time.Time, filters []database.DimensionFilter) database.ScrollDepthDistribution {
	t.Helper()
	dash := chBuildExplicitFiltered(t, cc, siteID, start, end, "day", 10, false, filters)
	if dash.ScrollDepth == nil {
		t.Fatalf("dashboard under %+v has no scroll_depth", filters)
	}
	return *dash.ScrollDepth
}

// TestCHPageScrollEquivalence: for every `by`, under no filter and under a request filter, the
// scroll read's `all` equals the dashboard's scroll_depth under `page is <path>`, and each row's
// depth equals it under `page is <path>` and `<by> is <value>`. Visits with a NULL value count in
// `all` and in no row; rows are ordered most visits first, then value, at most 20.
//
// MUTATION CHECK: partition sc_dim's windows by session_id alone (drop `, dim`) → the google row
// under by=referrer counts s4's and s7's whole visits, unlike the filtered dashboard.
func TestCHPageScrollEquivalence(t *testing.T) {
	c, siteID := rrSetupIn(t, rrDefaultTZ)
	cc := chClient(t)
	day := bruDate(2025, time.October, 28)
	end := day.AddDate(0, 0, 1).Add(-time.Microsecond)
	ensureVisitorEquivPartition(t, c, day)
	pageScrollFixture(t, c, siteID, day)
	chLoadSiteFixture(t, c, chRawConn(t), siteID)

	page := func(p string) database.DimensionFilter {
		return database.DimensionFilter{Dimension: "page", Operator: "is", Values: []string{p}}
	}
	requestFilters := [][]database.DimensionFilter{
		nil,
		{{Dimension: "country", Operator: "is", Values: []string{"BE"}}},
	}
	for _, rf := range requestFilters {
		for _, path := range []string{"/p", "/many"} {
			for _, by := range database.PageScrollDimensions {
				label := fmt.Sprintf("%s by=%s filters=%v", path, by, rf)
				got := pageScrollCH(t, cc, siteID, day, end, rf, path, by)
				if got.By != by {
					t.Errorf("%s: by = %q", label, got.By)
				}
				base := append(append([]database.DimensionFilter{}, rf...), page(path))
				if want := dashboardScroll(t, cc, siteID, day, end, base); got.All != want {
					t.Errorf("%s: all = %+v, dashboard %+v", label, got.All, want)
				}
				if len(got.Rows) > database.PageScrollRowLimit {
					t.Errorf("%s: %d rows, over the limit", label, len(got.Rows))
				}
				for i, r := range got.Rows {
					if r.Value == "" {
						t.Errorf("%s: row %d has an empty value", label, i)
					}
					if i > 0 {
						p := got.Rows[i-1]
						if p.Depth.TotalSessions < r.Depth.TotalSessions || (p.Depth.TotalSessions == r.Depth.TotalSessions && p.Value >= r.Value) {
							t.Errorf("%s: rows %d and %d out of order (%s %d, %s %d)", label, i-1, i, p.Value, p.Depth.TotalSessions, r.Value, r.Depth.TotalSessions)
						}
					}
					f := append(append([]database.DimensionFilter{}, base...), database.DimensionFilter{Dimension: by, Operator: "is", Values: []string{r.Value}})
					if want := dashboardScroll(t, cc, siteID, day, end, f); r.Depth != want {
						t.Errorf("%s: row %s = %+v, dashboard %+v", label, r.Value, r.Depth, want)
					}
				}
			}
		}
	}

	// Hand counts on /p, unfiltered: the fixture exercises what equality above relies on.
	d := func(s25, s50, s75, s100, total int) database.ScrollDepthDistribution {
		return database.ScrollDepthDistribution{Scroll25: s25, Scroll50: s50, Scroll75: s75, Scroll100: s100, TotalSessions: total}
	}
	byDevice := pageScrollCH(t, cc, siteID, day, end, nil, "/p", "device")
	// Visits: s1 80, s2 100 and 20, s3 55, s4 95, s7 70.
	if want := d(5, 5, 3, 1, 6); byDevice.All != want {
		t.Errorf("/p all = %+v, want %+v", byDevice.All, want)
	}
	// Three visits each: the tie is broken by value.
	if len(byDevice.Rows) != 2 || byDevice.Rows[0].Value != "desktop" || byDevice.Rows[0].Depth != d(2, 2, 2, 1, 3) ||
		byDevice.Rows[1].Value != "mobile" || byDevice.Rows[1].Depth != d(3, 3, 1, 0, 3) {
		t.Errorf("/p by device = %+v", byDevice.Rows)
	}
	byReferrer := pageScrollCH(t, cc, siteID, day, end, nil, "/p", "referrer")
	// google: s1 80, s4's first row 40, s7's two google visits 30 and 70; bing: s3 55. s2 (no
	// referrer) counts in all only.
	if len(byReferrer.Rows) != 2 || byReferrer.Rows[0].Value != "google" || byReferrer.Rows[0].Depth != d(4, 2, 1, 0, 4) ||
		byReferrer.Rows[1].Value != "bing" || byReferrer.Rows[1].Depth != d(1, 1, 0, 0, 1) {
		t.Errorf("/p by referrer = %+v", byReferrer.Rows)
	}
	if byReferrer.All != byDevice.All {
		t.Errorf("/p all differs by `by`: %+v vs %+v", byReferrer.All, byDevice.All)
	}
	byCountry := pageScrollCH(t, cc, siteID, day, end, nil, "/p", "country")
	sum := 0
	for _, r := range byCountry.Rows {
		sum += r.Depth.TotalSessions
	}
	if sum >= byCountry.All.TotalSessions {
		t.Errorf("/p by country: rows hold %d visits of %d; s2's visits (no country) must count in all only", sum, byCountry.All.TotalSessions)
	}

	// The limit: /many has 22 countries; BE (3 visits) first, then C01..C19 by value.
	many := pageScrollCH(t, cc, siteID, day, end, nil, "/many", "country")
	if len(many.Rows) != database.PageScrollRowLimit {
		t.Fatalf("/many by country: %d rows, want %d", len(many.Rows), database.PageScrollRowLimit)
	}
	if many.Rows[0].Value != "BE" || many.Rows[0].Depth.TotalSessions != 3 || many.Rows[1].Value != "C01" || many.Rows[19].Value != "C19" {
		t.Errorf("/many by country: first %s, second %s, last %s", many.Rows[0].Value, many.Rows[1].Value, many.Rows[19].Value)
	}
	if many.All.TotalSessions != 24 {
		t.Errorf("/many all = %d visits, want 24 (the cut rows still count)", many.All.TotalSessions)
	}
}
