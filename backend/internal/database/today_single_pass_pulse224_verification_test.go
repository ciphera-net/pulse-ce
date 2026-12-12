package database_test

// ══════════════════════════════════════════════════════════════════════════════════════════
// PULSE-224 — INDEPENDENT equivalence verification (Part B).
// ══════════════════════════════════════════════════════════════════════════════════════════
//
// Written by the independent equivalence tester, not the author of today_single_pass*.go. This
// file does not reuse that file's assertions or its tspInput/tspBuild/tspShadowDiffs helpers; it
// re-derives the comparison from the spec (an internal note
// latency/pulse-224-spec.md §5.1) and calls the REAL per-card Client methods (GetStatsForDateRange,
// GetTopPages, GetCountryStats, ...) as the oracle — never a hand-maintained "expected" literal —
// so a future change to either side cannot silently drift this test out of sync with production
// behaviour. It DOES reuse the seeding plumbing already in this package (rrSetup/rrSeedEvent/
// rrEvent/rrDayStart/rrTodayTS/rrLiveEnd/rrF64/rrLoc, rollup_reader_equivalence_test.go) — that is
// infrastructure, not the logic under test, and duplicating it would just be a second copy to keep
// in sync with migrations.
//
// Card-by-card tolerance follows the spec exactly: integers and bounce_rate exact; avg_duration /
// avg_visible_duration within 1e-9 relative (spec measured ≤1.24e-14); ranked cards compared as
// SETS keyed on (value[,parent]) — the spec's own §5.2 evidence shows tie-order is NOT preserved
// between the two paths and is not a bug.
//
// Covers every scenario PULSE-224's task names: an empty day, one session split by the 30-minute
// boundary, a same-microsecond tie between a pageview and a custom event (the "404 clone" shape
// measured in production — see visitors_trail_order_db_test.go's header comment), multiple
// visitors, UTM/campaign rows including a utm-only event with no pageview, goals (registered and
// unregistered), scroll depth (including on a non-pageview event), ties at a ranked card's limit
// boundary, and a non-UTC, non-half-hour-offset timezone near local midnight.

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── the comparator: every card, spec §5.1's rule, independently re-derived ────────────────

type p224vRow struct {
	pv, v  int
	br, ad *float64
}

func p224vFloatsClose(t *testing.T, label string, got, want *float64) {
	t.Helper()
	if (got == nil) != (want == nil) {
		t.Errorf("%s: nilness differs: got=%v want=%v", label, got, want)
		return
	}
	if got == nil {
		return
	}
	if *want == 0 {
		if *got != 0 {
			t.Errorf("%s: got %v, want exactly 0", label, *got)
		}
		return
	}
	if rel := math.Abs(*got-*want) / math.Abs(*want); rel > 1e-9 {
		t.Errorf("%s: got %v want %v (relative difference %v exceeds the spec's 1e-9 tolerance)", label, *got, *want, rel)
	}
}

func p224vExactFloats(t *testing.T, label string, got, want *float64) {
	t.Helper()
	if (got == nil) != (want == nil) {
		t.Errorf("%s: nilness differs: got=%v want=%v", label, got, want)
		return
	}
	if got != nil && *got != *want {
		t.Errorf("%s: got %v want %v (exact field — bounce_rate must match bit for bit)", label, *got, *want)
	}
}

// p224vCompareRankedSet compares two ranked/breakdown cards as SETS keyed by `key`, per spec
// §5.1 point 3 (a tie group may reorder; membership and every non-order field must still match).
func p224vCompareRankedSet(t *testing.T, card string, got, want map[string]p224vRow) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s: row count differs: single-pass=%d per-card=%d (single-pass=%v per-card=%v)", card, len(got), len(want), got, want)
	}
	for k, w := range want {
		g, ok := got[k]
		if !ok {
			t.Errorf("%s: key %q is in the per-card result but MISSING from the single pass (pv=%d v=%d)", card, k, w.pv, w.v)
			continue
		}
		if g.pv != w.pv {
			t.Errorf("%s[%s]: pageviews differ: single-pass=%d per-card=%d", card, k, g.pv, w.pv)
		}
		if g.v != w.v {
			t.Errorf("%s[%s]: visitors differ: single-pass=%d per-card=%d", card, k, g.v, w.v)
		}
		p224vExactFloats(t, card+"["+k+"].bounce_rate", g.br, w.br)
		p224vFloatsClose(t, card+"["+k+"].avg_duration", g.ad, w.ad)
	}
	for k, g := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("%s: key %q is in the single pass but MISSING from the per-card result (pv=%d v=%d)", card, k, g.pv, g.v)
		}
	}
}

// p224vKeys extracts a ranked card's row keys IN RETURNED ORDER. The set-based comparator above
// (p224vCompareRankedSet) cannot see a different member surviving a limit boundary — two
// same-size, same-membership sets compare equal even when a genuine tie resolved to a DIFFERENT
// row under the two query shapes (PULSE-236: the single pass's own tie-break and the per-card
// breakdown's tie-break must now collate identically, byte order, for that to be impossible).
func p224vKeys[T any](s []T, key func(T) string) []string {
	out := make([]string, len(s))
	for i, v := range s {
		out[i] = key(v)
	}
	return out
}

// p224vCompareKeyOrder asserts the two engines' row keys are equal IN POSITION, for the full
// returned slice (not just the same set) -- the order-sensitive sibling of p224vCompareRankedSet,
// which this always runs ALONGSIDE, never instead of (PULSE-236 step 2).
func p224vCompareKeyOrder(t *testing.T, card string, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s: order check: length differs: single-pass=%d per-card=%d (single-pass=%v per-card=%v)", card, len(got), len(want), got, want)
		return
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%s: order check: position %d differs: single-pass=%q per-card=%q (full single-pass=%v full per-card=%v)",
				card, i, got[i], want[i], got, want)
			return
		}
	}
}

func p224vSetFromReferrers(s []*database.TopReferrer) map[string]p224vRow {
	m := map[string]p224vRow{}
	for _, r := range s {
		m[r.Referrer] = p224vRow{r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration}
	}
	return m
}
func p224vSetFromChannels(s []*database.ChannelStat) map[string]p224vRow {
	m := map[string]p224vRow{}
	for _, r := range s {
		m[r.Channel] = p224vRow{r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration}
	}
	return m
}
func p224vSetFromLanguages(s []*database.LanguageStat) map[string]p224vRow {
	m := map[string]p224vRow{}
	for _, r := range s {
		m[r.Language] = p224vRow{r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration}
	}
	return m
}
func p224vSetFromTimezones(s []*database.TimezoneStat) map[string]p224vRow {
	m := map[string]p224vRow{}
	for _, r := range s {
		m[r.Timezone] = p224vRow{r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration}
	}
	return m
}
func p224vSetFromCountries(s []*database.CountryStat) map[string]p224vRow {
	m := map[string]p224vRow{}
	for _, r := range s {
		m[r.Country] = p224vRow{r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration}
	}
	return m
}
func p224vSetFromCities(s []*database.CityStat) map[string]p224vRow {
	m := map[string]p224vRow{}
	for _, r := range s {
		m[r.City+"\x1f"+r.Country] = p224vRow{r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration}
	}
	return m
}
func p224vSetFromRegions(s []*database.RegionStat) map[string]p224vRow {
	m := map[string]p224vRow{}
	for _, r := range s {
		m[r.Region+"\x1f"+r.Country] = p224vRow{r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration}
	}
	return m
}
func p224vSetFromBrowsers(s []*database.BrowserStat) map[string]p224vRow {
	m := map[string]p224vRow{}
	for _, r := range s {
		m[r.Browser] = p224vRow{r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration}
	}
	return m
}
func p224vSetFromOS(s []*database.OSStat) map[string]p224vRow {
	m := map[string]p224vRow{}
	for _, r := range s {
		m[r.OS] = p224vRow{r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration}
	}
	return m
}
func p224vSetFromDevices(s []*database.DeviceStat) map[string]p224vRow {
	m := map[string]p224vRow{}
	for _, r := range s {
		m[r.Device] = p224vRow{r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration}
	}
	return m
}
func p224vSetFromScreens(s []*database.ScreenResolutionStat) map[string]p224vRow {
	m := map[string]p224vRow{}
	for _, r := range s {
		m[r.ScreenResolution] = p224vRow{r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration}
	}
	return m
}
func p224vSetFromPages(s []*database.TopPage) map[string]p224vRow {
	m := map[string]p224vRow{}
	for _, r := range s {
		m[r.Path] = p224vRow{r.Pageviews, r.Visitors, r.BounceRate, r.AvgDuration}
	}
	return m
}
func p224vSetFromPathCounts(s []*database.TopPage) map[string]p224vRow {
	m := map[string]p224vRow{}
	for _, r := range s {
		m[r.Path] = p224vRow{r.Pageviews, r.Visitors, nil, nil} // entry/exit carry no rates
	}
	return m
}

// p224vCompareEverything runs every real per-card Client method against `today` and compares it
// to `dash` (the single-pass result for the SAME window), covering all 20 cards GetTodayDashboard
// answers. interval/limit/countryLimit/goalsLimit/hideUnknown must be exactly what `dash` was
// built with.
func p224vCompareEverything(t *testing.T, ctx context.Context, c *database.Client, siteID string,
	today, end time.Time, timezone string, interval string, limit, countryLimit, goalsLimit int, hideUnknown bool,
	dash *database.TodayDashboard) {
	t.Helper()

	wantStats, err := c.GetStatsForDateRange(ctx, siteID, today, end, timezone)
	if err != nil {
		t.Fatalf("GetStatsForDateRange: %v", err)
	}
	if dash.Stats.Pageviews != wantStats.Pageviews || dash.Stats.Visitors != wantStats.Visitors ||
		dash.Stats.BounceVisits != wantStats.BounceVisits || dash.Stats.DurationMeasuredVisits != wantStats.DurationMeasuredVisits ||
		dash.Stats.Visits != wantStats.Visits || dash.Stats.MeasuredVisits != wantStats.MeasuredVisits {
		t.Errorf("headline integers: single-pass=%+v per-card=%+v", dash.Stats, wantStats)
	}
	p224vExactFloats(t, "headline.bounce_rate", dash.Stats.BounceRate, wantStats.BounceRate)
	// avg_scroll_depth is a float64 sum-of-many-values/count average, the same numerical shape
	// as avg_duration below (NOT an integer ratio like bounce_rate) — so it is compared with the
	// same relative tolerance, not bit-for-bit. Confirmed, not assumed: at PULSE-236 scale
	// (458k events, ~69k visitors on one filtered card) this disagreed by 1.8e-13 relative
	// (54.51801572234653 vs 54.518015722346526) purely from IEEE754 summation-order noise
	// between Postgres's and ClickHouse's own internal summation order — 5,000x inside
	// p224vFloatsClose's 1e-9 tolerance, and the exact "last-digit noise at real scale, not
	// reproducible at small-fixture scale" the PULSE-236 ENGINE stream's own report predicted.
	p224vFloatsClose(t, "headline.avg_scroll_depth", dash.Stats.AvgScrollDepth, wantStats.AvgScrollDepth)
	p224vFloatsClose(t, "headline.avg_duration", dash.Stats.AvgDuration, wantStats.AvgDuration)
	p224vFloatsClose(t, "headline.avg_visible_duration", dash.Stats.AvgVisibleDuration, wantStats.AvgVisibleDuration)

	wantSeries, err := c.GetTimeSeriesStats(ctx, siteID, today, end, interval, nil, timezone)
	if err != nil {
		t.Fatalf("GetTimeSeriesStats: %v", err)
	}
	if len(dash.DailyStats) != len(wantSeries) {
		t.Fatalf("series: bucket count single-pass=%d per-card=%d", len(dash.DailyStats), len(wantSeries))
	}
	for i := range wantSeries {
		g, w := dash.DailyStats[i], wantSeries[i]
		if !g.Date.Equal(w.Date) || g.Pageviews != w.Pageviews || g.Visitors != w.Visitors {
			t.Errorf("series[%d]: single-pass=%+v per-card=%+v", i, g, w)
		}
		if (g.Visits == nil) != (w.Visits == nil) || (g.Visits != nil && *g.Visits != *w.Visits) {
			t.Errorf("series[%d].visits: single-pass=%v per-card=%v", i, g.Visits, w.Visits)
		}
		p224vExactFloats(t, fmt.Sprintf("series[%d].bounce_rate", i), g.BounceRate, w.BounceRate)
		p224vFloatsClose(t, fmt.Sprintf("series[%d].avg_duration", i), g.AvgDuration, w.AvgDuration)
	}

	wantScroll, err := c.GetScrollDepthDistribution(ctx, siteID, today, end, nil)
	if err != nil {
		t.Fatalf("GetScrollDepthDistribution: %v", err)
	}
	if dash.ScrollDepth == nil || *dash.ScrollDepth != *wantScroll {
		t.Errorf("scroll: single-pass=%+v per-card=%+v", dash.ScrollDepth, wantScroll)
	}

	wantReferrers, err := c.GetTopReferrers(ctx, siteID, today, end, limit, nil)
	if err != nil {
		t.Fatalf("GetTopReferrers: %v", err)
	}
	p224vCompareRankedSet(t, "referrer", p224vSetFromReferrers(dash.TopReferrers), p224vSetFromReferrers(wantReferrers))
	p224vCompareKeyOrder(t, "referrer",
		p224vKeys(dash.TopReferrers, func(r *database.TopReferrer) string { return r.Referrer }),
		p224vKeys(wantReferrers, func(r *database.TopReferrer) string { return r.Referrer }))

	wantChannels, err := c.GetChannelStats(ctx, siteID, today, end, nil)
	if err != nil {
		t.Fatalf("GetChannelStats: %v", err)
	}
	p224vCompareRankedSet(t, "channel", p224vSetFromChannels(dash.Channels), p224vSetFromChannels(wantChannels))
	p224vCompareKeyOrder(t, "channel",
		p224vKeys(dash.Channels, func(r *database.ChannelStat) string { return r.Channel }),
		p224vKeys(wantChannels, func(r *database.ChannelStat) string { return r.Channel }))

	wantLanguages, err := c.GetLanguageStats(ctx, siteID, today, end, limit, nil)
	if err != nil {
		t.Fatalf("GetLanguageStats: %v", err)
	}
	p224vCompareRankedSet(t, "language", p224vSetFromLanguages(dash.Languages), p224vSetFromLanguages(wantLanguages))
	p224vCompareKeyOrder(t, "language",
		p224vKeys(dash.Languages, func(r *database.LanguageStat) string { return r.Language }),
		p224vKeys(wantLanguages, func(r *database.LanguageStat) string { return r.Language }))

	wantTimezones, err := c.GetTimezoneStats(ctx, siteID, today, end, limit, nil)
	if err != nil {
		t.Fatalf("GetTimezoneStats: %v", err)
	}
	p224vCompareRankedSet(t, "timezone", p224vSetFromTimezones(dash.Timezones), p224vSetFromTimezones(wantTimezones))
	p224vCompareKeyOrder(t, "timezone",
		p224vKeys(dash.Timezones, func(r *database.TimezoneStat) string { return r.Timezone }),
		p224vKeys(wantTimezones, func(r *database.TimezoneStat) string { return r.Timezone }))

	wantCountries, err := c.GetCountryStats(ctx, siteID, today, end, countryLimit, nil, hideUnknown)
	if err != nil {
		t.Fatalf("GetCountryStats: %v", err)
	}
	p224vCompareRankedSet(t, "country", p224vSetFromCountries(dash.Countries), p224vSetFromCountries(wantCountries))
	p224vCompareKeyOrder(t, "country",
		p224vKeys(dash.Countries, func(r *database.CountryStat) string { return r.Country }),
		p224vKeys(wantCountries, func(r *database.CountryStat) string { return r.Country }))

	wantCities, err := c.GetCityStats(ctx, siteID, today, end, limit, nil, hideUnknown)
	if err != nil {
		t.Fatalf("GetCityStats: %v", err)
	}
	p224vCompareRankedSet(t, "city", p224vSetFromCities(dash.Cities), p224vSetFromCities(wantCities))
	p224vCompareKeyOrder(t, "city",
		p224vKeys(dash.Cities, func(r *database.CityStat) string { return r.City + "\x1f" + r.Country }),
		p224vKeys(wantCities, func(r *database.CityStat) string { return r.City + "\x1f" + r.Country }))

	wantRegions, err := c.GetRegionStats(ctx, siteID, today, end, limit, nil, hideUnknown)
	if err != nil {
		t.Fatalf("GetRegionStats: %v", err)
	}
	p224vCompareRankedSet(t, "region", p224vSetFromRegions(dash.Regions), p224vSetFromRegions(wantRegions))
	p224vCompareKeyOrder(t, "region",
		p224vKeys(dash.Regions, func(r *database.RegionStat) string { return r.Region + "\x1f" + r.Country }),
		p224vKeys(wantRegions, func(r *database.RegionStat) string { return r.Region + "\x1f" + r.Country }))

	wantBrowsers, err := c.GetBrowserStats(ctx, siteID, today, end, limit, nil)
	if err != nil {
		t.Fatalf("GetBrowserStats: %v", err)
	}
	p224vCompareRankedSet(t, "browser", p224vSetFromBrowsers(dash.Browsers), p224vSetFromBrowsers(wantBrowsers))
	p224vCompareKeyOrder(t, "browser",
		p224vKeys(dash.Browsers, func(r *database.BrowserStat) string { return r.Browser }),
		p224vKeys(wantBrowsers, func(r *database.BrowserStat) string { return r.Browser }))

	wantOS, err := c.GetOSStats(ctx, siteID, today, end, limit, nil)
	if err != nil {
		t.Fatalf("GetOSStats: %v", err)
	}
	p224vCompareRankedSet(t, "os", p224vSetFromOS(dash.OS), p224vSetFromOS(wantOS))
	p224vCompareKeyOrder(t, "os",
		p224vKeys(dash.OS, func(r *database.OSStat) string { return r.OS }),
		p224vKeys(wantOS, func(r *database.OSStat) string { return r.OS }))

	wantDevices, err := c.GetDeviceStats(ctx, siteID, today, end, limit, nil)
	if err != nil {
		t.Fatalf("GetDeviceStats: %v", err)
	}
	p224vCompareRankedSet(t, "device", p224vSetFromDevices(dash.Devices), p224vSetFromDevices(wantDevices))
	p224vCompareKeyOrder(t, "device",
		p224vKeys(dash.Devices, func(r *database.DeviceStat) string { return r.Device }),
		p224vKeys(wantDevices, func(r *database.DeviceStat) string { return r.Device }))

	wantScreens, err := c.GetScreenResolutionStats(ctx, siteID, today, end, limit, nil)
	if err != nil {
		t.Fatalf("GetScreenResolutionStats: %v", err)
	}
	p224vCompareRankedSet(t, "screen_resolution", p224vSetFromScreens(dash.ScreenResolutions), p224vSetFromScreens(wantScreens))
	p224vCompareKeyOrder(t, "screen_resolution",
		p224vKeys(dash.ScreenResolutions, func(r *database.ScreenResolutionStat) string { return r.ScreenResolution }),
		p224vKeys(wantScreens, func(r *database.ScreenResolutionStat) string { return r.ScreenResolution }))

	wantPages, err := c.GetTopPages(ctx, siteID, today, end, limit, nil)
	if err != nil {
		t.Fatalf("GetTopPages: %v", err)
	}
	p224vCompareRankedSet(t, "page", p224vSetFromPages(dash.TopPages), p224vSetFromPages(wantPages))
	p224vCompareKeyOrder(t, "page",
		p224vKeys(dash.TopPages, func(r *database.TopPage) string { return r.Path }),
		p224vKeys(wantPages, func(r *database.TopPage) string { return r.Path }))

	wantEntry, err := c.GetEntryPages(ctx, siteID, today, end, limit, nil)
	if err != nil {
		t.Fatalf("GetEntryPages: %v", err)
	}
	p224vCompareRankedSet(t, "entry", p224vSetFromPathCounts(dash.EntryPages), p224vSetFromPathCounts(wantEntry))
	p224vCompareKeyOrder(t, "entry",
		p224vKeys(dash.EntryPages, func(r *database.TopPage) string { return r.Path }),
		p224vKeys(wantEntry, func(r *database.TopPage) string { return r.Path }))

	wantExit, err := c.GetExitPages(ctx, siteID, today, end, limit, nil)
	if err != nil {
		t.Fatalf("GetExitPages: %v", err)
	}
	p224vCompareRankedSet(t, "exit", p224vSetFromPathCounts(dash.ExitPages), p224vSetFromPathCounts(wantExit))
	p224vCompareKeyOrder(t, "exit",
		p224vKeys(dash.ExitPages, func(r *database.TopPage) string { return r.Path }),
		p224vKeys(wantExit, func(r *database.TopPage) string { return r.Path }))

	wantCampaigns, err := c.GetCampaigns(ctx, siteID, today, end, limit, nil)
	if err != nil {
		t.Fatalf("GetCampaigns: %v", err)
	}
	type ckey struct{ s, m, cp, tm, ct string }
	campSet := func(cs []*database.CampaignStat) map[ckey]p224vRow {
		m := map[ckey]p224vRow{}
		for _, c := range cs {
			m[ckey{c.Source, c.Medium, c.Campaign, c.Term, c.Content}] = p224vRow{c.Pageviews, c.Visitors, c.BounceRate, c.AvgDuration}
		}
		return m
	}
	gotCamp, wantCamp := campSet(dash.Campaigns), campSet(wantCampaigns)
	if len(gotCamp) != len(wantCamp) {
		t.Errorf("campaign: row count single-pass=%d per-card=%d", len(gotCamp), len(wantCamp))
	}
	for k, w := range wantCamp {
		g, ok := gotCamp[k]
		if !ok {
			t.Errorf("campaign: key %+v missing from single pass", k)
			continue
		}
		if g.pv != w.pv || g.v != w.v {
			t.Errorf("campaign%+v: single-pass=(%d,%d) per-card=(%d,%d)", k, g.pv, g.v, w.pv, w.v)
		}
		p224vExactFloats(t, "campaign.bounce_rate", g.br, w.br)
		p224vFloatsClose(t, "campaign.avg_duration", g.ad, w.ad)
	}
	ckeyStr := func(k ckey) string { return k.s + "\x1f" + k.m + "\x1f" + k.cp + "\x1f" + k.tm + "\x1f" + k.ct }
	p224vCompareKeyOrder(t, "campaign",
		p224vKeys(dash.Campaigns, func(r *database.CampaignStat) string {
			return ckeyStr(ckey{r.Source, r.Medium, r.Campaign, r.Term, r.Content})
		}),
		p224vKeys(wantCampaigns, func(r *database.CampaignStat) string {
			return ckeyStr(ckey{r.Source, r.Medium, r.Campaign, r.Term, r.Content})
		}))

	wantGoals, err := c.GetGoalCounts(ctx, siteID, today, end, goalsLimit, nil)
	if err != nil {
		t.Fatalf("GetGoalCounts: %v", err)
	}
	goalSet := func(gs []*database.GoalCountStat) map[string][2]int {
		m := map[string][2]int{}
		for _, g := range gs {
			m[g.EventName] = [2]int{g.Count, g.Visitors}
		}
		return m
	}
	gotGoals, wantGoalSet := goalSet(dash.GoalCounts), goalSet(wantGoals)
	if len(gotGoals) != len(wantGoalSet) {
		t.Errorf("goal: row count single-pass=%d per-card=%d", len(gotGoals), len(wantGoalSet))
	}
	for k, w := range wantGoalSet {
		if g, ok := gotGoals[k]; !ok || g != w {
			t.Errorf("goal[%s]: single-pass=%v per-card=%v (present=%v)", k, gotGoals[k], w, ok)
		}
	}
	p224vCompareKeyOrder(t, "goal",
		p224vKeys(dash.GoalCounts, func(r *database.GoalCountStat) string { return r.EventName }),
		p224vKeys(wantGoals, func(r *database.GoalCountStat) string { return r.EventName }))
	for _, g := range dash.GoalCounts {
		if g.NativeCount != g.Count || g.NativeVisitors != g.Visitors {
			t.Errorf("goal %q: NativeCount/Visitors must equal the unmerged totals (no import on this site), got %+v", g.EventName, g)
		}
	}

	wantGroups, err := c.GetLanguageGroupStats(ctx, siteID, today, end, limit, nil)
	if err != nil {
		t.Fatalf("GetLanguageGroupStats: %v", err)
	}
	gg := map[string]*database.LanguageGroupStat{}
	for _, g := range dash.LanguageGroups {
		gg[g.Language] = g
	}
	wg := map[string]*database.LanguageGroupStat{}
	for _, g := range wantGroups {
		wg[g.Language] = g
	}
	if len(gg) != len(wg) {
		t.Errorf("language_group: count single-pass=%d per-card=%d", len(gg), len(wg))
	}
	for k, w := range wg {
		g, ok := gg[k]
		if !ok {
			t.Errorf("language_group %q: missing from single pass", k)
			continue
		}
		if g.Pageviews != w.Pageviews || g.Visitors != w.Visitors || g.LocaleCount != w.LocaleCount {
			t.Errorf("language_group %q: single-pass=%+v per-card=%+v", k, g, w)
		}
		if len(g.Members) != len(w.Members) {
			t.Errorf("language_group %q members: single-pass=%v per-card=%v", k, g.Members, w.Members)
		}
		p224vExactFloats(t, "language_group["+k+"].bounce_rate", g.BounceRate, w.BounceRate)
		p224vFloatsClose(t, "language_group["+k+"].avg_duration", g.AvgDuration, w.AvgDuration)
	}
}

// tspwBuild runs the single pass directly, exactly as buildDashboard's "on" branch would, and
// fails the test on any error (every scenario below is eligible: real "today" data, no filters,
// no import).
func tspwBuild(t *testing.T, c *database.Client, siteID, interval string, limit, countryLimit, goalsLimit int, hideUnknown bool, today, end, seriesEnd time.Time, tz string, loc *time.Location) *database.TodayDashboard {
	t.Helper()
	in := database.TodaySinglePassInput{
		SiteID: siteID, StartDate: today, EndDate: end, Timezone: tz, Loc: loc,
		SeriesEnd: seriesEnd, Interval: interval, Limit: limit,
		CountryLimit: countryLimit, GoalsLimit: goalsLimit, HideUnknownLocations: hideUnknown,
	}
	dash, err := c.GetTodayDashboard(context.Background(), in)
	if err != nil {
		t.Fatalf("GetTodayDashboard: %v (this scenario is expected to be eligible — if it genuinely is not, that is itself a finding, not a test bug)", err)
	}
	return dash
}

// ─── scenario 1: an empty day ───────────────────────────────────────────────────────────────

func TestPulse224IndependentEmptyDay(t *testing.T) {
	c, siteID := rrSetup(t)
	today := rrDayStart(0)
	end := rrLiveEnd(today)
	dash := tspwBuild(t, c, siteID, "hour", 10, 250, 100, false, today, end, end, rrTZ, rrLoc)
	p224vCompareEverything(t, context.Background(), c, siteID, today, end, rrTZ, "hour", 10, 250, 100, false, dash)
}

// ─── scenario 2: one session, two visits split by the 30-minute boundary ───────────────────
//
// 🔴 Anchored to MIDNIGHT, not to time.Now(): a fixed cumulative offset from `today` (the site-
// local midnight real "today", from rrDayStart) rather than "N hours/minutes ago". A gap big
// enough to test the 1800s visit boundary (minutes, not seconds) cannot safely be expressed as
// "ago from now" — running this suite shortly after local midnight would push an "N hours ago"
// timestamp into YESTERDAY, which is exactly what happened the first time this test was written
// (caught before commit: the harness measured the real clock and found it ran at 00:57 local,
// well past rrTodayTS's own 30-minute wraparound guarantee). Anchoring forward from midnight by
// a fixed offset is safe at any time of day the suite happens to run.

func TestPulse224IndependentVisitSplitBy30MinuteBoundary(t *testing.T) {
	c, siteID := rrSetup(t)
	today := rrDayStart(0)
	end := rrLiveEnd(today)
	at := func(offset time.Duration) time.Time { return today.Add(offset) }

	// Chronological order: /d, then +1800s (boundary, CONTINUES the visit) /c, then +1801s
	// (over the boundary, STARTS a new visit) /a, then +20s (continues) /b.
	dOff := 1 * time.Hour
	cOff := dOff + 1800*time.Second
	aOff := cOff + 1801*time.Second
	bOff := aOff + 20*time.Second

	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "vs-1", visitorID: "vs-v1", path: "/d", ts: at(dOff), engagedDuration: rrF64(9)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "vs-1", visitorID: "vs-v1", path: "/c", ts: at(cOff), engagedDuration: rrF64(15)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "vs-1", visitorID: "vs-v1", path: "/a", ts: at(aOff), engagedDuration: rrF64(10)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "vs-1", visitorID: "vs-v1", path: "/b", ts: at(bOff), engagedDuration: rrF64(20)})

	dash := tspwBuild(t, c, siteID, "hour", 10, 250, 100, false, today, end, end, rrTZ, rrLoc)
	wantStats, err := c.GetStatsForDateRange(context.Background(), siteID, today, end, rrTZ)
	if err != nil {
		t.Fatalf("GetStatsForDateRange: %v", err)
	}
	if wantStats.Visits != 2 {
		t.Fatalf("fixture sanity check failed: expected the per-card oracle itself to see 2 visits, got %d — the seeded gaps do not land where this test assumes", wantStats.Visits)
	}
	p224vCompareEverything(t, context.Background(), c, siteID, today, end, rrTZ, "hour", 10, 250, 100, false, dash)
}

// ─── scenario 3: a same-microsecond tie between a pageview and a custom event ──────────────
//
// Measured in production (visitors_trail_order_db_test.go): a site's own `404` event and the
// pageview it fired on are stamped in one tick. Seeded 404-FIRST so a row's insertion order
// cannot coincidentally agree with a timestamp-only sort — if either path's visit marking or
// scroll population relies on an implicit, unstated tie-break, this is the shape that would
// expose a divergence between the two paths.

func TestPulse224IndependentTimestampTiePageviewAndCustomEvent(t *testing.T) {
	c, siteID := rrSetup(t)
	today := rrDayStart(0)
	end := rrLiveEnd(today)
	at := func(offset time.Duration) time.Time { return today.Add(offset) }

	tie := at(2 * time.Hour)
	// 404 inserted first.
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "tie-1", visitorID: "tie-v1", eventName: "404", path: "/missing", ts: tie, scrollDepth: rrF64(60)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "tie-1", visitorID: "tie-v1", path: "/missing", ts: tie, engagedDuration: rrF64(8), scrollDepth: rrF64(35)})
	// A later pageview in the same visit so the visit has somewhere to go.
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "tie-1", visitorID: "tie-v1", path: "/next", ts: tie.Add(5 * time.Second), engagedDuration: rrF64(12)})
	// A second session with no tie, for contrast.
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "tie-2", visitorID: "tie-v2", path: "/solo", ts: at(1 * time.Hour), scrollDepth: rrF64(90)})

	dash := tspwBuild(t, c, siteID, "hour", 10, 250, 100, false, today, end, end, rrTZ, rrLoc)
	p224vCompareEverything(t, context.Background(), c, siteID, today, end, rrTZ, "hour", 10, 250, 100, false, dash)
}

// ─── scenario 4: multiple visitors, dimensions, and ties at a ranked card's limit boundary ──

func TestPulse224IndependentMultipleVisitorsAndLimitTies(t *testing.T) {
	c, siteID := rrSetup(t)
	today := rrDayStart(0)
	end := rrLiveEnd(today)
	at := func(offset time.Duration) time.Time { return today.Add(offset) }

	countries := []string{"BE", "FR", "DE", "NL", "US", "GB"}
	browsers := []string{"Chrome", "Firefox", "Safari", "Edge"}
	for i := 0; i < 8; i++ {
		sess := "mv-s" + string(rune('a'+i))
		visitor := "mv-v" + string(rune('a'+i))
		path := "/p" + string(rune('a'+(i%3))) // only 3 distinct paths across 8 visitors -> real ties at a small limit
		rrSeedEvent(t, c, siteID, rrEvent{
			sessionID: sess, visitorID: visitor, path: path,
			country: countries[i%len(countries)], browser: browsers[i%len(browsers)],
			referrer: "google.com", ts: at(time.Duration(i+1) * 30 * time.Minute), engagedDuration: rrF64(float64(10 + i)),
		})
	}

	// Ask for only 2 of the 3 distinct paths — guarantees the two-phase page/entry/exit
	// candidate-boundary logic (spec §3.4 rows 4-6) has a real cut to make.
	dash := tspwBuild(t, c, siteID, "hour", 2, 250, 100, false, today, end, end, rrTZ, rrLoc)
	p224vCompareEverything(t, context.Background(), c, siteID, today, end, rrTZ, "hour", 2, 250, 100, false, dash)

	// And once more unlimited, so the FULL dimension sets (no boundary at all) are also proven.
	dashFull := tspwBuild(t, c, siteID, "hour", 100, 250, 100, false, today, end, end, rrTZ, rrLoc)
	p224vCompareEverything(t, context.Background(), c, siteID, today, end, rrTZ, "hour", 100, 250, 100, false, dashFull)
}

// ─── scenario 4b: a standard dimension's ranking is (visitors DESC, pageviews DESC), not the
// reverse — a case where the two orders DISAGREE, not merely tie ──────────────────────────────
//
// MUTATION TARGET: swapping todaySinglePassDimOrderBy to `pageviews DESC, visitors DESC` is NOT
// caught by TestPulse224IndependentMultipleVisitorsAndLimitTies above, because every session
// there has exactly one pageview, so pageviews and visitors are equal per key and the two
// orderings cannot disagree. This scenario makes them disagree on purpose: referrer "many-pv"
// gets 5 pageviews from a SINGLE visitor; referrer "many-v" gets 2 pageviews from TWO distinct
// visitors. Under the real rule "many-v" (2 visitors) outranks "many-pv" (1 visitor) regardless
// of pageview count — so limit=1 must return "many-v", unambiguously (not a tie, not a
// boundary case the spec allows to reorder).

func TestPulse224IndependentDimensionRanksByVisitorsNotPageviews(t *testing.T) {
	c, siteID := rrSetup(t)
	today := rrDayStart(0)
	end := rrLiveEnd(today)
	at := func(offset time.Duration) time.Time { return today.Add(offset) }

	// many-pv: one visitor, one visit, 5 pageviews (same referrer on every row).
	for i := 0; i < 5; i++ {
		rrSeedEvent(t, c, siteID, rrEvent{
			sessionID: "rk-s1", visitorID: "rk-v1", path: "/p" + string(rune('a'+i)),
			referrer: "many-pv.example", ts: at(time.Duration(i) * 10 * time.Second), engagedDuration: rrF64(5),
		})
	}
	// many-v: two distinct visitors, one pageview each.
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "rk-s2", visitorID: "rk-v2", path: "/q", referrer: "many-v.example", ts: at(1 * time.Hour), engagedDuration: rrF64(5)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "rk-s3", visitorID: "rk-v3", path: "/r", referrer: "many-v.example", ts: at(2 * time.Hour), engagedDuration: rrF64(5)})

	// Sanity: the oracle itself must show the two referrers in the stated shape before asserting
	// anything about ranking — otherwise a failure below would be ambiguous between "the
	// fixture doesn't test what this comment claims" and "the single pass is wrong".
	wantAll, err := c.GetTopReferrers(context.Background(), siteID, today, end, 10, nil)
	if err != nil {
		t.Fatalf("GetTopReferrers: %v", err)
	}
	var pv, v map[string]bool = map[string]bool{}, map[string]bool{}
	for _, r := range wantAll {
		switch r.Referrer {
		case "many-pv.example":
			if r.Pageviews != 5 || r.Visitors != 1 {
				t.Fatalf("fixture sanity: many-pv.example got pv=%d v=%d, want 5/1", r.Pageviews, r.Visitors)
			}
			pv["ok"] = true
		case "many-v.example":
			if r.Pageviews != 2 || r.Visitors != 2 {
				t.Fatalf("fixture sanity: many-v.example got pv=%d v=%d, want 2/2", r.Pageviews, r.Visitors)
			}
			v["ok"] = true
		}
	}
	if !pv["ok"] || !v["ok"] {
		t.Fatalf("fixture sanity: expected both referrers present in the oracle's own (unlimited) result, got %+v", wantAll)
	}

	dash := tspwBuild(t, c, siteID, "hour", 1, 250, 100, false, today, end, end, rrTZ, rrLoc)
	wantTop1, err := c.GetTopReferrers(context.Background(), siteID, today, end, 1, nil)
	if err != nil {
		t.Fatalf("GetTopReferrers limit=1: %v", err)
	}
	if len(wantTop1) != 1 || wantTop1[0].Referrer != "many-v.example" {
		t.Fatalf("fixture/oracle sanity: expected the per-card oracle's own top-1 to be many-v.example, got %+v", wantTop1)
	}
	if len(dash.TopReferrers) != 1 || dash.TopReferrers[0].Referrer != "many-v.example" {
		t.Errorf("single pass ranked referrer[0] wrong: got %+v, want many-v.example (2 visitors beats many-pv.example's 1 visitor, regardless of its 5 pageviews)", dash.TopReferrers)
	}
}

// ─── scenario 5: UTM / campaign rows, including a utm-tagged event with NO pageview ─────────

func TestPulse224IndependentCampaignsIncludingPageviewlessUTM(t *testing.T) {
	c, siteID := rrSetup(t)
	today := rrDayStart(0)
	end := rrLiveEnd(today)
	at := func(offset time.Duration) time.Time { return today.Add(offset) }

	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "cp-1", visitorID: "cp-v1", path: "/landing",
		utmSource: "newsletter", utmMedium: "email", utmCampaign: "oct-launch", ts: at(3 * time.Hour), engagedDuration: rrF64(22)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "cp-1", visitorID: "cp-v1", eventName: "signup",
		utmSource: "newsletter", utmMedium: "email", utmCampaign: "oct-launch", ts: at(3*time.Hour + 3*time.Second)})
	// A utm event with NO pageview anywhere in its session — campaignsSide's LEFT JOIN must
	// still count it, with unmeasured (nil) rates. Note: the campaign card's "pageviews" column
	// is actually a count of qualifying utm-tagged EVENTS, not specifically pageview events (the
	// native query's `slice` CTE carries no `event_name = 'pageview'` filter) — so this row's
	// own "pageviews" is 1, not 0. Verified identically on both paths below; see the dedicated
	// assertion after the generic comparator for the exact expected shape.
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "cp-2", visitorID: "cp-v2", eventName: "click",
		utmSource: "ads", utmMedium: "cpc", ts: at(1 * time.Hour)})

	dash := tspwBuild(t, c, siteID, "hour", 10, 250, 100, false, today, end, end, rrTZ, rrLoc)
	p224vCompareEverything(t, context.Background(), c, siteID, today, end, rrTZ, "hour", 10, 250, 100, false, dash)

	// Independently confirm the pageview-less row is actually present, with the shape just
	// described — the generic comparator above would also pass if BOTH sides simply dropped the
	// row, which would hide a real bug. Assert it exists directly.
	found := false
	for _, camp := range dash.Campaigns {
		if camp.Source == "ads" && camp.Medium == "cpc" {
			found = true
			if camp.Visitors != 1 || camp.Pageviews != 1 {
				t.Errorf("pageview-less utm campaign row: got visitors=%d pageviews=%d, want 1/1 (one qualifying utm event)", camp.Visitors, camp.Pageviews)
			}
			if camp.BounceRate != nil || camp.AvgDuration != nil {
				t.Errorf("pageview-less utm campaign row must carry unmeasured (nil) rates, got bounce=%v avg=%v", camp.BounceRate, camp.AvgDuration)
			}
		}
	}
	if !found {
		t.Error("the pageview-less utm campaign row (source=ads, medium=cpc) is missing from the single pass entirely")
	}
}

// ─── scenario 6: goals — registered and unregistered display names, repeated within a session ──

func TestPulse224IndependentGoalsRegisteredAndUnregistered(t *testing.T) {
	c, siteID := rrSetup(t)
	today := rrDayStart(0)
	end := rrLiveEnd(today)
	at := func(offset time.Duration) time.Time { return today.Add(offset) }

	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "gl-1", visitorID: "gl-v1", path: "/a", ts: at(3 * time.Hour)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "gl-1", visitorID: "gl-v1", eventName: "signup", ts: at(3*time.Hour + 5*time.Second)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "gl-1", visitorID: "gl-v1", eventName: "signup", ts: at(3*time.Hour + 6*time.Second)}) // fires twice in one session
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "gl-2", visitorID: "gl-v2", eventName: "purchase", ts: at(1 * time.Hour)})             // no goals row registered for this one
	if _, err := c.DB().Exec(`INSERT INTO goals (site_id, event_name, name) VALUES ($1, 'signup', 'Sign Up')`, siteID); err != nil {
		t.Fatalf("seed goal: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM goals WHERE site_id = $1`, siteID) })

	dash := tspwBuild(t, c, siteID, "hour", 10, 250, 100, false, today, end, end, rrTZ, rrLoc)
	p224vCompareEverything(t, context.Background(), c, siteID, today, end, rrTZ, "hour", 10, 250, 100, false, dash)

	for _, g := range dash.GoalCounts {
		switch g.EventName {
		case "signup":
			if g.Count != 2 || g.Visitors != 1 { // same session fires twice: count=2, one person
				t.Errorf("signup: got count=%d visitors=%d, want count=2 visitors=1", g.Count, g.Visitors)
			}
			if g.DisplayName == nil || *g.DisplayName != "Sign Up" {
				t.Errorf("signup display name: got %v, want \"Sign Up\"", g.DisplayName)
			}
		case "purchase":
			if g.DisplayName != nil {
				t.Errorf("purchase has no registered goal row; display name must be nil, got %v", *g.DisplayName)
			}
		}
	}
}

// ─── scenario 7: scroll depth, including on a non-pageview event ──────────────────────────

func TestPulse224IndependentScrollDepthIncludingNonPageviewEvent(t *testing.T) {
	c, siteID := rrSetup(t)
	today := rrDayStart(0)
	end := rrLiveEnd(today)
	at := func(offset time.Duration) time.Time { return today.Add(offset) }

	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "sc-1", visitorID: "sc-v1", path: "/a", ts: at(1 * time.Hour), scrollDepth: rrF64(30)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "sc-2", visitorID: "sc-v2", path: "/b", ts: at(2 * time.Hour), scrollDepth: rrF64(60)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "sc-3", visitorID: "sc-v3", path: "/c", ts: at(3 * time.Hour), scrollDepth: rrF64(80)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "sc-4", visitorID: "sc-v4", path: "/d", ts: at(4 * time.Hour), scrollDepth: rrF64(100)})
	// A scroll beacon riding on a CUSTOM event, no pageview in its session at all (spec §3.4 row
	// 21: "0 non-pageview scroll rows on the fixture; production allows them" — exercise exactly
	// that: GetScrollDepthDistribution's own ordered_events CTE carries no event_name filter).
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "sc-5", visitorID: "sc-v5", eventName: "video_progress", ts: at(5 * time.Hour), scrollDepth: rrF64(55)})

	dash := tspwBuild(t, c, siteID, "hour", 10, 250, 100, false, today, end, end, rrTZ, rrLoc)
	p224vCompareEverything(t, context.Background(), c, siteID, today, end, rrTZ, "hour", 10, 250, 100, false, dash)

	if dash.ScrollDepth.TotalSessions != 5 {
		t.Errorf("expected all 5 scroll-carrying rows (4 pageviews + 1 custom event) to count, got TotalSessions=%d", dash.ScrollDepth.TotalSessions)
	}
}

// ─── scenario 8: a non-UTC, non-half-hour timezone, events straddling local midnight ───────
//
// Asia/Kathmandu is UTC+5:45 — neither a whole hour nor a half hour, exactly the shape
// DATE_TRUNC('hour', timestamp AT TIME ZONE tz) arithmetic could get subtly wrong on one side
// and not the other. One event just after site-LOCAL midnight (the very first possible instant
// of "today"), one well inside the day: both anchored forward from `today`, with no dependency
// on the real wall clock at all.

func TestPulse224IndependentNonUTCTimezoneNearMidnight(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Kathmandu")
	if err != nil {
		t.Fatalf("load Asia/Kathmandu: %v", err)
	}
	c, siteID := rrSetup(t)
	if _, err := c.DB().Exec(`UPDATE sites SET timezone = 'Asia/Kathmandu' WHERE id = $1`, siteID); err != nil {
		t.Fatalf("set site timezone: %v", err)
	}

	now := time.Now().In(loc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	end := today.AddDate(0, 0, 1).Add(-time.Microsecond)
	at := func(offset time.Duration) time.Time { return today.Add(offset) }

	// A pageview 2 minutes after local midnight (the start of today's window), one mid-morning,
	// one mid-afternoon — three different hour buckets, all safely anchored forward from
	// midnight regardless of what the real clock says right now.
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "tz-1", visitorID: "tz-v1", path: "/early", ts: at(2 * time.Minute), engagedDuration: rrF64(5)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "tz-2", visitorID: "tz-v2", path: "/mid", ts: at(9 * time.Hour), engagedDuration: rrF64(5)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "tz-3", visitorID: "tz-v3", path: "/late", ts: at(15 * time.Hour), engagedDuration: rrF64(5)})

	seriesEnd := end
	if time.Now().Before(seriesEnd) {
		seriesEnd = time.Now()
	}
	dash := tspwBuild(t, c, siteID, "hour", 10, 250, 100, false, today, end, seriesEnd, "Asia/Kathmandu", loc)
	p224vCompareEverything(t, context.Background(), c, siteID, today, end, "Asia/Kathmandu", "hour", 10, 250, 100, false, dash)

	if dash.Stats.Pageviews != 3 {
		t.Fatalf("fixture sanity: expected 3 pageviews inside the Kathmandu-local day, got %d — check the seeded instants are actually inside [today,end)", dash.Stats.Pageviews)
	}
}

// ─── scenario 9: hideUnknownLocations, with a mix of known and wholly-unknown geo rows ─────

func TestPulse224IndependentHideUnknownLocations(t *testing.T) {
	c, siteID := rrSetup(t)
	today := rrDayStart(0)
	end := rrLiveEnd(today)
	at := func(offset time.Duration) time.Time { return today.Add(offset) }

	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "hu-1", visitorID: "hu-v1", path: "/a", country: "BE", city: "Ghent", ts: at(2 * time.Hour)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "hu-2", visitorID: "hu-v2", path: "/b", ts: at(1 * time.Hour)}) // no country/city at all

	for _, hide := range []bool{false, true} {
		dash := tspwBuild(t, c, siteID, "hour", 10, 250, 100, hide, today, end, end, rrTZ, rrLoc)
		p224vCompareEverything(t, context.Background(), c, siteID, today, end, rrTZ, "hour", 10, 250, 100, hide, dash)
	}
}

// ─── scenario 10: interval=day, a pure period=today request is exactly one bucket ─────────

func TestPulse224IndependentDayInterval(t *testing.T) {
	c, siteID := rrSetup(t)
	today := rrDayStart(0)
	end := rrLiveEnd(today)
	at := func(offset time.Duration) time.Time { return today.Add(offset) }

	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "di-1", visitorID: "di-v1", path: "/a", ts: at(2 * time.Hour), engagedDuration: rrF64(9)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "di-2", visitorID: "di-v2", path: "/b", ts: at(30 * time.Minute)})

	dash := tspwBuild(t, c, siteID, "day", 10, 250, 100, false, today, end, end, rrTZ, rrLoc)
	if len(dash.DailyStats) != 1 {
		t.Fatalf("a pure period=today, interval=day request must be exactly one bucket, got %d", len(dash.DailyStats))
	}
	wantSeries, err := c.GetTimeSeriesStats(context.Background(), siteID, today, end, "day", nil, rrTZ)
	if err != nil {
		t.Fatalf("GetTimeSeriesStats day: %v", err)
	}
	if len(wantSeries) != 1 {
		t.Fatalf("oracle itself must also be one bucket, got %d", len(wantSeries))
	}
	g, w := dash.DailyStats[0], wantSeries[0]
	if !g.Date.Equal(w.Date) || g.Pageviews != w.Pageviews || g.Visitors != w.Visitors {
		t.Errorf("day bucket: single-pass=%+v per-card=%+v", g, w)
	}
	if (g.Visits == nil) != (w.Visits == nil) || (g.Visits != nil && *g.Visits != *w.Visits) {
		t.Errorf("day bucket visits: single-pass=%v per-card=%v", g.Visits, w.Visits)
	}
	p224vExactFloats(t, "day bucket bounce_rate", g.BounceRate, w.BounceRate)
	p224vFloatsClose(t, "day bucket avg_duration", g.AvgDuration, w.AvgDuration)
}
