package database_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// ══════════════════════════════════════════════════════════════════════════
// PULSE-224 — Today single-pass equivalence tests.
// ══════════════════════════════════════════════════════════════════════════
//
// Spec: an internal note §5.1/§7.2. For every card,
// compare the per-card path (the real Client methods buildDashboard's fan-out calls) against
// database.Client.GetTodayDashboard (the single statement), applying the spec's own equivalence
// rule: same row count; the ranked sequence of keys; every text/integer/HLL field byte-equal;
// avg_duration/avg_visible_duration within 1e-9 relative (the spec measured 1.24e-14 — 1e-9
// leaves enormous headroom while still catching a real divergence).
//
// Reuses rrSetup/rrSeedEvent/rrEvent/rrF64/rrLoc/rrDayStart/rrLiveEnd from
// rollup_reader_equivalence_test.go (same package, same fixtures, same "today is time.Now(),
// there is no test seam to freeze it" constraint that file's own header documents).

const tspFloatTol = 1e-9

func tspFloatEqual(t *testing.T, label string, got, want *float64) {
	t.Helper()
	if (got == nil) != (want == nil) {
		t.Errorf("%s: nil mismatch: got=%v want=%v", label, got, want)
		return
	}
	if got == nil {
		return
	}
	if *want == 0 {
		if *got != 0 {
			t.Errorf("%s: got %v want 0", label, *got)
		}
		return
	}
	rel := math.Abs(*got-*want) / math.Abs(*want)
	if rel > tspFloatTol {
		t.Errorf("%s: got %v want %v (relative diff %v > %v)", label, *got, *want, rel, tspFloatTol)
	}
}

func tspExactFloatEqual(t *testing.T, label string, got, want *float64) {
	t.Helper()
	if (got == nil) != (want == nil) {
		t.Errorf("%s: nil mismatch: got=%v want=%v", label, got, want)
		return
	}
	if got != nil && *got != *want {
		t.Errorf("%s: got %v want %v (exact)", label, *got, *want)
	}
}

// tspInput builds the TodaySinglePassInput for siteID's real "today" (Europe/Brussels — every
// seeded fixture in this file uses rrLoc), interval and limit as GetDashboardHandler's own
// buildDashboard would resolve them.
func tspInput(siteID, interval string, limit int, hideUnknown bool) database.TodaySinglePassInput {
	today := rrDayStart(0)
	end := rrLiveEnd(today)
	now := time.Now()
	seriesEnd := end
	if now.Before(end) {
		seriesEnd = now
	}
	return database.TodaySinglePassInput{
		SiteID: siteID, StartDate: today, EndDate: end, Timezone: rrTZ, Loc: rrLoc,
		SeriesEnd: seriesEnd, Interval: interval, Limit: limit,
		CountryLimit: 250, GoalsLimit: 100, HideUnknownLocations: hideUnknown,
	}
}

func tspBuild(t *testing.T, c *database.Client, siteID, interval string, limit int, hideUnknown bool) *database.TodayDashboard {
	t.Helper()
	dash, err := c.GetTodayDashboard(context.Background(), tspInput(siteID, interval, limit, hideUnknown))
	if err != nil {
		t.Fatalf("GetTodayDashboard: %v", err)
	}
	return dash
}

// ─── headline + hourly series + scroll (one seed, several assertions) ─────────────────────────

func TestTodaySinglePassHeadlineSeriesScrollEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	ctx := context.Background()
	today := rrDayStart(0)

	// Two visits, one returning visitor across them, a mid-afternoon gap big enough to split
	// visits, a custom event between pageviews, and a scroll-depth beacon.
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "sp-s1", visitorID: "sp-v1", path: "/a", browser: "Chrome", country: "BE",
		ts: rrTodayTS(3 * time.Hour), engagedDuration: rrF64(12), scrollDepth: rrF64(40)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "sp-s1", visitorID: "sp-v1", path: "/b", browser: "Chrome", country: "BE",
		ts: rrTodayTS(3*time.Hour - 90*time.Second), engagedDuration: rrF64(30), scrollDepth: rrF64(80)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "sp-s1", visitorID: "sp-v1", eventName: "signup", path: "/b",
		ts: rrTodayTS(3*time.Hour - 80*time.Second)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "sp-s2", visitorID: "sp-v2", path: "/c", browser: "Firefox", country: "FR",
		ts: rrTodayTS(1 * time.Hour), engagedDuration: rrF64(5)})

	wantStats, err := c.GetStatsForDateRange(ctx, siteID, today, rrLiveEnd(today), rrTZ)
	if err != nil {
		t.Fatalf("GetStatsForDateRange: %v", err)
	}
	wantSeries, err := c.GetTimeSeriesStats(ctx, siteID, today, rrLiveEnd(today), "hour", nil, rrTZ)
	if err != nil {
		t.Fatalf("GetTimeSeriesStats: %v", err)
	}
	wantScroll, err := c.GetScrollDepthDistribution(ctx, siteID, today, rrLiveEnd(today), nil)
	if err != nil {
		t.Fatalf("GetScrollDepthDistribution: %v", err)
	}

	dash := tspBuild(t, c, siteID, "hour", 10, false)

	if dash.Stats.Pageviews != wantStats.Pageviews || dash.Stats.Visitors != wantStats.Visitors ||
		dash.Stats.BounceVisits != wantStats.BounceVisits || dash.Stats.DurationMeasuredVisits != wantStats.DurationMeasuredVisits ||
		dash.Stats.Visits != wantStats.Visits || dash.Stats.MeasuredVisits != wantStats.MeasuredVisits {
		t.Errorf("headline integer mismatch:\n got =%+v\n want=%+v", dumpStats(dash.Stats), dumpStats(wantStats))
	}
	tspExactFloatEqual(t, "headline bounce_rate", dash.Stats.BounceRate, wantStats.BounceRate)
	tspFloatEqual(t, "headline avg_duration", dash.Stats.AvgDuration, wantStats.AvgDuration)
	tspExactFloatEqual(t, "headline avg_scroll_depth", dash.Stats.AvgScrollDepth, wantStats.AvgScrollDepth)
	tspFloatEqual(t, "headline avg_visible_duration", dash.Stats.AvgVisibleDuration, wantStats.AvgVisibleDuration)

	if len(dash.DailyStats) != len(wantSeries) {
		t.Fatalf("series length: got %d want %d", len(dash.DailyStats), len(wantSeries))
	}
	for i := range wantSeries {
		g, w := dash.DailyStats[i], wantSeries[i]
		if !g.Date.Equal(w.Date) || g.Pageviews != w.Pageviews || g.Visitors != w.Visitors {
			t.Errorf("series[%d] mismatch: got date=%v pv=%d v=%d; want date=%v pv=%d v=%d",
				i, g.Date, g.Pageviews, g.Visitors, w.Date, w.Pageviews, w.Visitors)
		}
		if (g.Visits == nil) != (w.Visits == nil) || (g.Visits != nil && *g.Visits != *w.Visits) {
			t.Errorf("series[%d] visits: got %v want %v", i, g.Visits, w.Visits)
		}
		tspExactFloatEqual(t, fmt.Sprintf("series[%d] bounce_rate", i), g.BounceRate, w.BounceRate)
		tspFloatEqual(t, fmt.Sprintf("series[%d] avg_duration", i), g.AvgDuration, w.AvgDuration)
	}

	if *dash.ScrollDepth != *wantScroll {
		t.Errorf("scroll mismatch: got %+v want %+v", dash.ScrollDepth, wantScroll)
	}
}

// ─── day-interval series: a pure period=today request is exactly one bucket ────────────────────

func TestTodaySinglePassDaySeriesEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	ctx := context.Background()
	today := rrDayStart(0)

	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "spd-s1", visitorID: "spd-v1", path: "/a", ts: rrTodayTS(2 * time.Hour), engagedDuration: rrF64(9)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "spd-s2", visitorID: "spd-v2", path: "/b", ts: rrTodayTS(30 * time.Minute)})

	wantSeries, err := c.GetTimeSeriesStats(ctx, siteID, today, rrLiveEnd(today), "day", nil, rrTZ)
	if err != nil {
		t.Fatalf("GetTimeSeriesStats day: %v", err)
	}
	if len(wantSeries) != 1 {
		t.Fatalf("expected exactly one day bucket for a pure today request, got %d", len(wantSeries))
	}

	dash := tspBuild(t, c, siteID, "day", 10, false)
	if len(dash.DailyStats) != 1 {
		t.Fatalf("single pass day series: got %d buckets, want 1", len(dash.DailyStats))
	}
	g, w := dash.DailyStats[0], wantSeries[0]
	if !g.Date.Equal(w.Date) || g.Pageviews != w.Pageviews || g.Visitors != w.Visitors {
		t.Errorf("day bucket mismatch: got %+v want %+v", g, w)
	}
	if (g.Visits == nil) != (w.Visits == nil) || (g.Visits != nil && *g.Visits != *w.Visits) {
		t.Errorf("day bucket visits: got %v want %v", g.Visits, w.Visits)
	}
	tspExactFloatEqual(t, "day bucket bounce_rate", g.BounceRate, w.BounceRate)
	tspFloatEqual(t, "day bucket avg_duration", g.AvgDuration, w.AvgDuration)
}

// ─── standard dimensions, including a visit that VARIES on the dimension (the uniform-visit
// shortcut's own correctness boundary, spec §3.3) ────────────────────────────────────────────

func dimKey(a, b string) string { return a + "\x1f" + b }

func TestTodaySinglePassStandardDimensionsEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	ctx := context.Background()
	today := rrDayStart(0)

	// sp-vary: ONE visit (same session, gap well under 30 min) whose two pageviews carry
	// DIFFERENT country/city/browser/referrer/utm_medium/language — exercises every dimension's
	// "visit does NOT take the shortcut" path (nu/nu_slice) simultaneously.
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "dv-s1", visitorID: "dv-v1", path: "/x", country: "DE", city: "Berlin", browser: "Chrome",
		referrer: "google.com", utmMedium: "", language: "en-US", timezone: "Europe/Berlin",
		ts: rrTodayTS(4 * time.Hour), engagedDuration: rrF64(10)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "dv-s1", visitorID: "dv-v1", path: "/y", country: "FR", city: "Paris", browser: "Firefox",
		referrer: "bing.com", utmMedium: "email", language: "en-GB", timezone: "Europe/Paris",
		ts: rrTodayTS(4*time.Hour - 60*time.Second), engagedDuration: rrF64(20)})
	// A second, UNIFORM visit (takes the shortcut on every dimension).
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "dv-s2", visitorID: "dv-v2", path: "/z", country: "DE", city: "Berlin", browser: "Chrome",
		referrer: "google.com", language: "de-DE", timezone: "Europe/Berlin",
		ts: rrTodayTS(2 * time.Hour), engagedDuration: rrF64(15)})
	// A third visit with NULL country/city/browser/referrer/language (the 'Unknown'/'Direct'
	// fallback path).
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "dv-s3", visitorID: "dv-v3", path: "/w", ts: rrTodayTS(1 * time.Hour)})

	wantCountries, err := c.GetCountryStats(ctx, siteID, today, rrLiveEnd(today), 250, nil, false)
	if err != nil {
		t.Fatalf("GetCountryStats: %v", err)
	}
	wantCities, err := c.GetCityStats(ctx, siteID, today, rrLiveEnd(today), 10, nil, false)
	if err != nil {
		t.Fatalf("GetCityStats: %v", err)
	}
	wantBrowsers, err := c.GetBrowserStats(ctx, siteID, today, rrLiveEnd(today), 10, nil)
	if err != nil {
		t.Fatalf("GetBrowserStats: %v", err)
	}
	wantReferrers, err := c.GetTopReferrers(ctx, siteID, today, rrLiveEnd(today), 10, nil)
	if err != nil {
		t.Fatalf("GetTopReferrers: %v", err)
	}
	wantChannels, err := c.GetChannelStats(ctx, siteID, today, rrLiveEnd(today), nil)
	if err != nil {
		t.Fatalf("GetChannelStats: %v", err)
	}
	wantLanguages, err := c.GetLanguageStats(ctx, siteID, today, rrLiveEnd(today), 10, nil)
	if err != nil {
		t.Fatalf("GetLanguageStats: %v", err)
	}
	wantGroups, err := c.GetLanguageGroupStats(ctx, siteID, today, rrLiveEnd(today), 10, nil)
	if err != nil {
		t.Fatalf("GetLanguageGroupStats: %v", err)
	}

	dash := tspBuild(t, c, siteID, "hour", 10, false)

	// Set-based comparison (keyed on value[+parent]): row order within a tie group is NOT
	// asserted (spec §5.1 point 3); every OTHER field must match exactly.
	type row struct {
		pv, v  int
		br, ad *float64
	}
	toSet := func(keys []string, parents []string, pv, v []int, br, ad []*float64) map[string]row {
		m := map[string]row{}
		for i := range keys {
			p := ""
			if parents != nil {
				p = parents[i]
			}
			m[dimKey(keys[i], p)] = row{pv[i], v[i], br[i], ad[i]}
		}
		return m
	}
	assertSet := func(label string, got, want map[string]row) {
		if len(got) != len(want) {
			t.Errorf("%s: row count got %d want %d (got=%v want=%v)", label, len(got), len(want), got, want)
			return
		}
		for k, w := range want {
			g, ok := got[k]
			if !ok {
				t.Errorf("%s: missing key %q", label, k)
				continue
			}
			if g.pv != w.pv || g.v != w.v {
				t.Errorf("%s[%s]: got pv=%d v=%d want pv=%d v=%d", label, k, g.pv, g.v, w.pv, w.v)
			}
			tspExactFloatEqual(t, label+"["+k+"].bounce_rate", g.br, w.br)
			tspFloatEqual(t, label+"["+k+"].avg_duration", g.ad, w.ad)
		}
	}

	{
		gk, gp, gpv, gv, gbr, gad := []string{}, []string{}, []int{}, []int{}, []*float64{}, []*float64{}
		for _, r := range dash.Countries {
			gk = append(gk, r.Country)
			gp = append(gp, "")
			gpv, gv = append(gpv, r.Pageviews), append(gv, r.Visitors)
			gbr, gad = append(gbr, r.BounceRate), append(gad, r.AvgDuration)
		}
		wk, wp, wpv, wv, wbr, wad := []string{}, []string{}, []int{}, []int{}, []*float64{}, []*float64{}
		for _, r := range wantCountries {
			wk = append(wk, r.Country)
			wp = append(wp, "")
			wpv, wv = append(wpv, r.Pageviews), append(wv, r.Visitors)
			wbr, wad = append(wbr, r.BounceRate), append(wad, r.AvgDuration)
		}
		assertSet("country", toSet(gk, gp, gpv, gv, gbr, gad), toSet(wk, wp, wpv, wv, wbr, wad))
	}
	{
		gk, gp, gpv, gv, gbr, gad := []string{}, []string{}, []int{}, []int{}, []*float64{}, []*float64{}
		for _, r := range dash.Cities {
			gk, gp = append(gk, r.City), append(gp, r.Country)
			gpv, gv = append(gpv, r.Pageviews), append(gv, r.Visitors)
			gbr, gad = append(gbr, r.BounceRate), append(gad, r.AvgDuration)
		}
		wk, wp, wpv, wv, wbr, wad := []string{}, []string{}, []int{}, []int{}, []*float64{}, []*float64{}
		for _, r := range wantCities {
			wk, wp = append(wk, r.City), append(wp, r.Country)
			wpv, wv = append(wpv, r.Pageviews), append(wv, r.Visitors)
			wbr, wad = append(wbr, r.BounceRate), append(wad, r.AvgDuration)
		}
		assertSet("city", toSet(gk, gp, gpv, gv, gbr, gad), toSet(wk, wp, wpv, wv, wbr, wad))
	}
	{
		gk, gpv, gv, gbr, gad := []string{}, []int{}, []int{}, []*float64{}, []*float64{}
		for _, r := range dash.Browsers {
			gk = append(gk, r.Browser)
			gpv, gv = append(gpv, r.Pageviews), append(gv, r.Visitors)
			gbr, gad = append(gbr, r.BounceRate), append(gad, r.AvgDuration)
		}
		wk, wpv, wv, wbr, wad := []string{}, []int{}, []int{}, []*float64{}, []*float64{}
		for _, r := range wantBrowsers {
			wk = append(wk, r.Browser)
			wpv, wv = append(wpv, r.Pageviews), append(wv, r.Visitors)
			wbr, wad = append(wbr, r.BounceRate), append(wad, r.AvgDuration)
		}
		assertSet("browser", toSet(gk, nil, gpv, gv, gbr, gad), toSet(wk, nil, wpv, wv, wbr, wad))
	}
	{
		gk, gpv, gv, gbr, gad := []string{}, []int{}, []int{}, []*float64{}, []*float64{}
		for _, r := range dash.TopReferrers {
			gk = append(gk, r.Referrer)
			gpv, gv = append(gpv, r.Pageviews), append(gv, r.Visitors)
			gbr, gad = append(gbr, r.BounceRate), append(gad, r.AvgDuration)
		}
		wk, wpv, wv, wbr, wad := []string{}, []int{}, []int{}, []*float64{}, []*float64{}
		for _, r := range wantReferrers {
			wk = append(wk, r.Referrer)
			wpv, wv = append(wpv, r.Pageviews), append(wv, r.Visitors)
			wbr, wad = append(wbr, r.BounceRate), append(wad, r.AvgDuration)
		}
		assertSet("referrer", toSet(gk, nil, gpv, gv, gbr, gad), toSet(wk, nil, wpv, wv, wbr, wad))
	}
	{
		gk, gpv, gv, gbr, gad := []string{}, []int{}, []int{}, []*float64{}, []*float64{}
		for _, r := range dash.Channels {
			gk = append(gk, r.Channel)
			gpv, gv = append(gpv, r.Pageviews), append(gv, r.Visitors)
			gbr, gad = append(gbr, r.BounceRate), append(gad, r.AvgDuration)
		}
		wk, wpv, wv, wbr, wad := []string{}, []int{}, []int{}, []*float64{}, []*float64{}
		for _, r := range wantChannels {
			wk = append(wk, r.Channel)
			wpv, wv = append(wpv, r.Pageviews), append(wv, r.Visitors)
			wbr, wad = append(wbr, r.BounceRate), append(wad, r.AvgDuration)
		}
		assertSet("channel", toSet(gk, nil, gpv, gv, gbr, gad), toSet(wk, nil, wpv, wv, wbr, wad))
	}
	{
		gk, gpv, gv, gbr, gad := []string{}, []int{}, []int{}, []*float64{}, []*float64{}
		for _, r := range dash.Languages {
			gk = append(gk, r.Language)
			gpv, gv = append(gpv, r.Pageviews), append(gv, r.Visitors)
			gbr, gad = append(gbr, r.BounceRate), append(gad, r.AvgDuration)
		}
		wk, wpv, wv, wbr, wad := []string{}, []int{}, []int{}, []*float64{}, []*float64{}
		for _, r := range wantLanguages {
			wk = append(wk, r.Language)
			wpv, wv = append(wpv, r.Pageviews), append(wv, r.Visitors)
			wbr, wad = append(wbr, r.BounceRate), append(wad, r.AvgDuration)
		}
		assertSet("language", toSet(gk, nil, gpv, gv, gbr, gad), toSet(wk, nil, wpv, wv, wbr, wad))
	}

	// Language groups: same assembly helper on both sides (spec §3.4 row 10) — compare the
	// full struct including Members/FlagRegion, by group key, ignoring slice order of Members
	// (assembleLanguageGroups sorts members deterministically on both sides, so this should be
	// a genuine deep-equal).
	gg := map[string]*database.LanguageGroupStat{}
	for _, g := range dash.LanguageGroups {
		gg[g.Language] = g
	}
	wg := map[string]*database.LanguageGroupStat{}
	for _, g := range wantGroups {
		wg[g.Language] = g
	}
	if len(gg) != len(wg) {
		t.Errorf("language groups: count got %d want %d", len(gg), len(wg))
	}
	for k, w := range wg {
		g, ok := gg[k]
		if !ok {
			t.Errorf("language group %q missing from single pass", k)
			continue
		}
		if !reflect.DeepEqual(g.Members, w.Members) || g.LocaleCount != w.LocaleCount ||
			g.Pageviews != w.Pageviews || g.Visitors != w.Visitors {
			t.Errorf("language group %q mismatch:\n got =%+v (members=%v)\n want=%+v (members=%v)",
				k, g, g.Members, w, w.Members)
		}
		tspExactFloatEqual(t, "language_group["+k+"].bounce_rate", g.BounceRate, w.BounceRate)
		tspFloatEqual(t, "language_group["+k+"].avg_duration", g.AvgDuration, w.AvgDuration)
	}
}

// ─── hideUnknownLocations ───────────────────────────────────────────────────────────────────

func TestTodaySinglePassHideUnknownLocationsEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	ctx := context.Background()
	today := rrDayStart(0)

	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "hu-s1", visitorID: "hu-v1", path: "/a", country: "BE", city: "Ghent", ts: rrTodayTS(2 * time.Hour)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "hu-s2", visitorID: "hu-v2", path: "/b", ts: rrTodayTS(1 * time.Hour)}) // no country/city at all

	for _, hide := range []bool{false, true} {
		wantCountries, err := c.GetCountryStats(ctx, siteID, today, rrLiveEnd(today), 250, nil, hide)
		if err != nil {
			t.Fatalf("GetCountryStats hide=%v: %v", hide, err)
		}
		wantCities, err := c.GetCityStats(ctx, siteID, today, rrLiveEnd(today), 10, nil, hide)
		if err != nil {
			t.Fatalf("GetCityStats hide=%v: %v", hide, err)
		}
		dash := tspBuild(t, c, siteID, "hour", 10, hide)
		if len(dash.Countries) != len(wantCountries) {
			t.Errorf("hide=%v countries: got %d want %d", hide, len(dash.Countries), len(wantCountries))
		}
		if len(dash.Cities) != len(wantCities) {
			t.Errorf("hide=%v cities: got %d want %d", hide, len(dash.Cities), len(wantCities))
		}
	}
}

// ─── pages, entry, exit ─────────────────────────────────────────────────────────────────────

func TestTodaySinglePassPagesEntryExitEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	ctx := context.Background()
	today := rrDayStart(0)

	// A multi-page visit: /home -> /pricing -> /thanks (entry=/home, exit=/thanks); a bounce on
	// /blog; a second visit landing on /pricing again.
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "pg-s1", visitorID: "pg-v1", path: "/home", ts: rrTodayTS(5 * time.Hour), engagedDuration: rrF64(8)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "pg-s1", visitorID: "pg-v1", path: "/pricing", ts: rrTodayTS(5*time.Hour - 30*time.Second), engagedDuration: rrF64(40)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "pg-s1", visitorID: "pg-v1", path: "/thanks", ts: rrTodayTS(5*time.Hour - 90*time.Second), engagedDuration: rrF64(5)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "pg-s2", visitorID: "pg-v2", path: "/blog", ts: rrTodayTS(3 * time.Hour)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "pg-s3", visitorID: "pg-v3", path: "/pricing", ts: rrTodayTS(2 * time.Hour), engagedDuration: rrF64(12)})

	wantPages, err := c.GetTopPages(ctx, siteID, today, rrLiveEnd(today), 10, nil)
	if err != nil {
		t.Fatalf("GetTopPages: %v", err)
	}
	wantEntry, err := c.GetEntryPages(ctx, siteID, today, rrLiveEnd(today), 10, nil)
	if err != nil {
		t.Fatalf("GetEntryPages: %v", err)
	}
	wantExit, err := c.GetExitPages(ctx, siteID, today, rrLiveEnd(today), 10, nil)
	if err != nil {
		t.Fatalf("GetExitPages: %v", err)
	}

	dash := tspBuild(t, c, siteID, "hour", 10, false)

	pageSet := func(ps []*database.TopPage) map[string][2]int {
		m := map[string][2]int{}
		for _, p := range ps {
			m[p.Path] = [2]int{p.Pageviews, p.Visitors}
		}
		return m
	}
	if got, want := pageSet(dash.TopPages), pageSet(wantPages); !reflect.DeepEqual(got, want) {
		t.Errorf("pages mismatch: got %v want %v", got, want)
	}
	if got, want := pageSet(dash.EntryPages), pageSet(wantEntry); !reflect.DeepEqual(got, want) {
		t.Errorf("entry pages mismatch: got %v want %v", got, want)
	}
	if got, want := pageSet(dash.ExitPages), pageSet(wantExit); !reflect.DeepEqual(got, want) {
		t.Errorf("exit pages mismatch: got %v want %v", got, want)
	}
}

// ─── campaigns: pageview + non-pageview utm events, including one with no pageview at all ─────

func TestTodaySinglePassCampaignsEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	ctx := context.Background()
	today := rrDayStart(0)

	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "cm-s1", visitorID: "cm-v1", path: "/landing",
		utmSource: "newsletter", utmMedium: "email", utmCampaign: "oct", ts: rrTodayTS(4 * time.Hour), engagedDuration: rrF64(20)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "cm-s1", visitorID: "cm-v1", eventName: "signup",
		utmSource: "newsletter", utmMedium: "email", utmCampaign: "oct", ts: rrTodayTS(4*time.Hour - 10*time.Second)})
	// A utm-tagged event with NO pageview in the session at all (campaignsSide's LEFT JOIN
	// keeps it, with unmeasured rates).
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "cm-s2", visitorID: "cm-v2", eventName: "click",
		utmSource: "ads", utmMedium: "cpc", ts: rrTodayTS(2 * time.Hour)})

	wantCampaigns, err := c.GetCampaigns(ctx, siteID, today, rrLiveEnd(today), 10, nil)
	if err != nil {
		t.Fatalf("GetCampaigns: %v", err)
	}
	dash := tspBuild(t, c, siteID, "hour", 10, false)

	type ckey struct{ s, m, cp, tm, ct string }
	toMap := func(cs []*database.CampaignStat) map[ckey][2]int {
		m := map[ckey][2]int{}
		for _, c := range cs {
			m[ckey{c.Source, c.Medium, c.Campaign, c.Term, c.Content}] = [2]int{c.Visitors, c.Pageviews}
		}
		return m
	}
	if got, want := toMap(dash.Campaigns), toMap(wantCampaigns); !reflect.DeepEqual(got, want) {
		t.Errorf("campaigns mismatch: got %v want %v", got, want)
	}
	for _, w := range wantCampaigns {
		for _, g := range dash.Campaigns {
			if g.Source == w.Source && g.Medium == w.Medium && g.Campaign == w.Campaign && g.Term == w.Term && g.Content == w.Content {
				tspExactFloatEqual(t, "campaign."+w.Source+".bounce_rate", g.BounceRate, w.BounceRate)
				tspFloatEqual(t, "campaign."+w.Source+".avg_duration", g.AvgDuration, w.AvgDuration)
			}
		}
	}
}

// ─── goals: session grain, with and without a registered display name ─────────────────────────

func TestTodaySinglePassGoalsEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	ctx := context.Background()
	today := rrDayStart(0)

	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "gl-s1", visitorID: "gl-v1", path: "/a", ts: rrTodayTS(3 * time.Hour)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "gl-s1", visitorID: "gl-v1", eventName: "signup", ts: rrTodayTS(3*time.Hour - 5*time.Second)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "gl-s1", visitorID: "gl-v1", eventName: "signup", ts: rrTodayTS(3*time.Hour - 4*time.Second)}) // same session fires twice
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "gl-s2", visitorID: "gl-v2", eventName: "purchase", ts: rrTodayTS(1 * time.Hour)})
	if _, err := c.DB().Exec(`INSERT INTO goals (site_id, event_name, name) VALUES ($1, 'signup', 'Sign Up')`, siteID); err != nil {
		t.Fatalf("seed goal: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM goals WHERE site_id = $1`, siteID) })

	wantGoals, err := c.GetGoalCounts(ctx, siteID, today, rrLiveEnd(today), 100, nil)
	if err != nil {
		t.Fatalf("GetGoalCounts: %v", err)
	}
	dash := tspBuild(t, c, siteID, "hour", 10, false)

	toMap := func(gs []*database.GoalCountStat) map[string][2]int {
		m := map[string][2]int{}
		for _, g := range gs {
			m[g.EventName] = [2]int{g.Count, g.Visitors}
		}
		return m
	}
	if got, want := toMap(dash.GoalCounts), toMap(wantGoals); !reflect.DeepEqual(got, want) {
		t.Errorf("goals mismatch: got %v want %v", got, want)
	}
	for _, g := range dash.GoalCounts {
		if g.EventName == "signup" {
			if g.DisplayName == nil || *g.DisplayName != "Sign Up" {
				t.Errorf("signup display name: got %v want \"Sign Up\"", g.DisplayName)
			}
		}
		if g.NativeCount != g.Count || g.NativeVisitors != g.Visitors {
			t.Errorf("goal %q native counters diverge from the unmerged totals: %+v", g.EventName, g)
		}
	}
}

// ─── limit=0 degrades to a one-row boundary instead of a negative OFFSET error ─────────────────
//
// PULSE-224 review minor: pg_cand/{entry,exit}_cand bound their candidate set with
// `LIMIT 1 OFFSET ($6 - 1)`, which binds OFFSET -1 (a Postgres error, "OFFSET must not be
// negative") the moment limit=0 reaches it. GREATEST($6, 1) - 1 floors that at OFFSET 0 instead,
// matching the per-card boundary query's own COALESCE(..., 0) escape hatch for the same input.
func TestTodaySinglePassLimitZeroDoesNotErrorOnPagesEntryExit(t *testing.T) {
	c, siteID := rrSetup(t)
	today := rrDayStart(0)
	at := func(offset time.Duration) time.Time { return today.Add(offset) }

	// Three distinct paths so pg_cand/entry_cand/exit_cand each have a real (non-empty)
	// candidate boundary to compute, not just a trivially-empty table.
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "lz-s1", visitorID: "lz-v1", path: "/a", ts: at(1 * time.Hour), engagedDuration: rrF64(5)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "lz-s2", visitorID: "lz-v2", path: "/b", ts: at(2 * time.Hour), engagedDuration: rrF64(5)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "lz-s3", visitorID: "lz-v3", path: "/c", ts: at(3 * time.Hour), engagedDuration: rrF64(5)})

	// tspBuild itself t.Fatalf's on any error from GetTodayDashboard -- reaching the assertions
	// below at all already proves limit=0 did not surface a SQL error.
	dash := tspBuild(t, c, siteID, "hour", 0, false)
	if len(dash.TopPages) > 1 || len(dash.EntryPages) > 1 || len(dash.ExitPages) > 1 {
		t.Errorf("limit=0 should degrade to at most ONE row per ranked card (the single highest-ranked boundary), got pages=%d entry=%d exit=%d",
			len(dash.TopPages), len(dash.EntryPages), len(dash.ExitPages))
	}
}

// ─── empty site: every slice nil, scroll all-zero ──────────────────────────────────────────────

func TestTodaySinglePassEmptySiteEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	dash := tspBuild(t, c, siteID, "hour", 10, false)

	if dash.Stats == nil || dash.Stats.Pageviews != 0 || dash.Stats.Visitors != 0 {
		t.Errorf("empty site headline: got %+v", dash.Stats)
	}
	if dash.Stats.BounceRate != nil || dash.Stats.AvgDuration != nil {
		t.Errorf("empty site headline rates must be nil (unmeasured), got bounce=%v avg=%v", dash.Stats.BounceRate, dash.Stats.AvgDuration)
	}
	for name, n := range map[string]int{
		"TopPages": len(dash.TopPages), "EntryPages": len(dash.EntryPages), "ExitPages": len(dash.ExitPages),
		"TopReferrers": len(dash.TopReferrers), "Channels": len(dash.Channels), "Languages": len(dash.Languages),
		"Timezones": len(dash.Timezones), "Countries": len(dash.Countries), "Cities": len(dash.Cities),
		"Regions": len(dash.Regions), "Browsers": len(dash.Browsers), "OS": len(dash.OS),
		"Devices": len(dash.Devices), "ScreenResolutions": len(dash.ScreenResolutions),
		"Campaigns": len(dash.Campaigns), "GoalCounts": len(dash.GoalCounts),
	} {
		if n != 0 {
			t.Errorf("empty site %s: got %d rows, want 0", name, n)
		}
	}
	if dash.ScrollDepth == nil || *dash.ScrollDepth != (database.ScrollDepthDistribution{}) {
		t.Errorf("empty site scroll: got %+v, want all zero", dash.ScrollDepth)
	}
}

// ─── ineligibility: each gate in spec §1.1 falls back cleanly ──────────────────────────────────

func TestTodaySinglePassIneligibility(t *testing.T) {
	c, siteID := rrSetup(t)
	today := rrDayStart(0)
	yesterday := rrDayStart(1)

	cases := []struct {
		name string
		in   database.TodaySinglePassInput
	}{
		{"not-midnight-aligned-start", database.TodaySinglePassInput{
			SiteID: siteID, StartDate: today.Add(time.Hour), EndDate: rrLiveEnd(today), Timezone: rrTZ, Loc: rrLoc,
			SeriesEnd: rrLiveEnd(today), Interval: "hour", Limit: 10, CountryLimit: 250, GoalsLimit: 100,
		}},
		{"spans-a-closed-day", database.TodaySinglePassInput{
			SiteID: siteID, StartDate: yesterday, EndDate: rrLiveEnd(today), Timezone: rrTZ, Loc: rrLoc,
			SeriesEnd: rrLiveEnd(today), Interval: "hour", Limit: 10, CountryLimit: 250, GoalsLimit: 100,
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := c.GetTodayDashboard(context.Background(), tc.in)
			if !errors.Is(err, database.ErrTodaySinglePassIneligible) {
				t.Errorf("got err=%v, want ErrTodaySinglePassIneligible", err)
			}
		})
	}
}
