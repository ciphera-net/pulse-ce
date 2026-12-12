package daystate_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/database"
)

// TestSharedBuildDaystateMatchesRawBuildBothGrains (PULSE-331, pulse-backend#1056): the card
// readers' shared build answered from per-day state (chdash.GetSharedBuildDaystate) must equal the
// raw ClickHouse build (chdash.GetDashboardCH) over the same range at the shared build's own list
// floor (chdash.SharedBuildListLimit): the headline, BOTH series grains (a shared build serves
// SeriesForInterval("hour") and ("day") to whichever reader joins it, so both must be filled and
// both must match), and the card lists. Also: SeriesDay never aliases DailyStats' rows.
//
// Mutation: in GetSharedBuildDaystate, drop the mergeSeriesHour call (or assign SeriesHour from the
// day rows) and the hour-grain comparison fails; merge the dashboard at in.Interval "hour" instead
// of "day" and the SeriesDay comparison fails.
// sevenDayStateFixture seeds seven Asia/Tbilisi days of traffic (several hours a day, a 13-path
// tail, one repeat visitor across the first and last day), builds every day's settled state, and
// returns a client and the shared-build input over the whole range.
func sevenDayStateFixture(t *testing.T) (*chdash.Client, database.TodaySinglePassInput, []time.Time) {
	t.Helper()
	addr := dsAddr(t)
	db := dsDB(t)
	dsApplySchema(t, db)

	siteID := uuid.New().String()
	loc := mustLoc(t, "Asia/Tbilisi")
	start := time.Date(2026, 4, 6, 0, 0, 0, 0, loc)
	days := make([]time.Time, 7)
	for i := range days {
		days[i] = start.AddDate(0, 0, i)
	}
	end := days[6].AddDate(0, 0, 1)

	browsers := []string{"Chrome", "Firefox", "Safari", "Edge"}
	countries := []string{"GE", "BE", "FR", "DE", "US"}
	var events []rawEvent
	for i, d := range days {
		// Traffic spread over several hours of each day, so the hour grain has distinct buckets
		// per day, and more pages than a dashboard card shows, so the lists carry a tail.
		for s := 0; s < 6; s++ {
			sid := fmt.Sprintf("s%s-%d", d.Format("20060102"), s)
			vid := fmt.Sprintf("v%s-%d", d.Format("20060102"), s)
			hour := time.Duration(1+(s*4+i)%22) * time.Hour
			events = append(events,
				rawEvent{sessionID: sid, visitorID: vid, path: fmt.Sprintf("/p/%d", (s+i)%13),
					country: countries[(s+i)%len(countries)], city: "City", browser: browsers[s%len(browsers)], os: "Linux",
					ts: d.Add(hour), scrollDepth: ptr(int16(10 * (s + 1)))},
				rawEvent{sessionID: sid, visitorID: vid, path: fmt.Sprintf("/p/%d", (s+i+5)%13),
					country: countries[(s+i)%len(countries)], city: "City", browser: browsers[s%len(browsers)], os: "Linux",
					ts: d.Add(hour + 3*time.Minute), duration: ptr(float64(30 + s))},
			)
		}
		if i == 0 || i == 6 {
			events = append(events, rawEvent{sessionID: "repeat-" + d.Format("20060102"), visitorID: "repeat-visitor",
				path: "/blog", country: "GE", city: "Tbilisi", browser: "Chrome", os: "Android", ts: d.Add(20 * time.Hour)})
		}
	}
	dsSeed(t, db, siteID, events)
	dsSetWatermark(t, db, 9100)

	b := daystate.NewBuilder(db)
	lsn, commitTime, err := precut.Watermark(context.Background(), db)
	if err != nil {
		t.Fatalf("Watermark: %v", err)
	}
	for _, d := range days {
		if _, err := b.BuildChunk(context.Background(), daystate.BuildChunkInput{
			SiteID: siteID, TZ: loc.String(), Loc: loc, Days: []time.Time{d},
			Tier: daystate.Settled, BuiltLSN: lsn, BuiltCommitTime: commitTime,
		}); err != nil {
			t.Fatalf("BuildChunk(%s): %v", d, err)
		}
	}

	chClient := dsChClient(t, addr)
	in := buildSinglePassInput(siteID, start, end, loc, false)
	in.Limit = chdash.SharedBuildListLimit
	return chClient, in, days
}

func TestSharedBuildDaystateMatchesRawBuildBothGrains(t *testing.T) {
	chClient, in, _ := sevenDayStateFixture(t)

	raw, err := chClient.GetDashboardCH(context.Background(), in, time.Now(), 2*time.Second)
	if err != nil {
		t.Fatalf("raw GetDashboardCH: %v", err)
	}
	got, err := chClient.GetSharedBuildDaystate(context.Background(), in, "off")
	if err != nil {
		t.Fatalf("GetSharedBuildDaystate: %v", err)
	}

	assertStatsEqual(t, got.Stats, raw.Stats)

	assertSeriesEqual(t, "SeriesDay", got.SeriesDay, raw.SeriesDay)
	if len(raw.SeriesDay) != 7 {
		t.Fatalf("fixture sanity: raw SeriesDay has %d rows, want 7", len(raw.SeriesDay))
	}
	assertSeriesEqual(t, "SeriesHour", got.SeriesHour, raw.SeriesHour)
	if len(raw.SeriesHour) != 7*24 {
		t.Fatalf("fixture sanity: raw SeriesHour has %d rows, want %d", len(raw.SeriesHour), 7*24)
	}
	nonZeroHours := 0
	for _, h := range raw.SeriesHour {
		if h.Pageviews > 0 {
			nonZeroHours++
		}
	}
	if nonZeroHours < 20 {
		t.Fatalf("fixture sanity: only %d non-empty hours; the hour grain is not being exercised", nonZeroHours)
	}

	for i := range got.SeriesDay {
		if i < len(got.DailyStats) && got.SeriesDay[i] == got.DailyStats[i] {
			t.Fatalf("SeriesDay[%d] aliases DailyStats[%d]: a shared build must allocate them separately", i, i)
		}
		if i < len(got.DailyStats) && got.SeriesDay[i].Visits != nil && got.SeriesDay[i].Visits == got.DailyStats[i].Visits {
			t.Fatalf("SeriesDay[%d].Visits aliases DailyStats[%d].Visits", i, i)
		}
	}

	assertIntMapEqual(t, "pages", pageSetByPath(got.TopPages), pageSetByPath(raw.TopPages))
	assertIntMapEqual(t, "countries", countryVisitorsByValue(got.Countries), countryVisitorsByValue(raw.Countries))
	gotBrowsers, rawBrowsers := map[string]int{}, map[string]int{}
	for _, r := range got.Browsers {
		gotBrowsers[r.Browser] = r.Visitors
	}
	for _, r := range raw.Browsers {
		rawBrowsers[r.Browser] = r.Visitors
	}
	assertIntMapEqual(t, "browsers", gotBrowsers, rawBrowsers)
	if len(raw.TopPages) < 13 {
		t.Fatalf("fixture sanity: raw TopPages has %d rows, want the 13-path tail", len(raw.TopPages))
	}
}

func assertSeriesEqual(t *testing.T, name string, got, want []*database.DailyStat) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s length: got %d want %d", name, len(got), len(want))
	}
	for i := range want {
		g, w := got[i], want[i]
		if !g.Date.Equal(w.Date) || g.Pageviews != w.Pageviews || g.Visitors != w.Visitors {
			t.Errorf("%s[%d]: got date=%s pv=%d vis=%d want date=%s pv=%d vis=%d", name, i,
				g.Date.Format(time.RFC3339), g.Pageviews, g.Visitors, w.Date.Format(time.RFC3339), w.Pageviews, w.Visitors)
		}
		if (g.Visits == nil) != (w.Visits == nil) || (g.Visits != nil && *g.Visits != *w.Visits) {
			t.Errorf("%s[%d] visits: got %v want %v", name, i, g.Visits, w.Visits)
		}
	}
}

func assertIntMapEqual(t *testing.T, name string, got, want map[string]int) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s: got %d values want %d (got=%v want=%v)", name, len(got), len(want), got, want)
	}
	for k, w := range want {
		if g, ok := got[k]; !ok || g != w {
			t.Errorf("%s[%s]: got %v want %d", name, k, got[k], w)
		}
	}
}
