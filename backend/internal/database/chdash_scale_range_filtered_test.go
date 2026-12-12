package database_test

import (
	"context"
	"database/sql"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chfilter"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/database"
)

// This file extends TestCHDashboardScaleEquivalence (chdash_scale_equivalence_test.go) and
// TestCHDashboardScaleWeekEquivalence (chdash_scale_week_equivalence_test.go, PULSE-236 perf
// stream) with the one scale shape neither already covers: FILTERED dashboards, at the 10M-row
// loadtest fixture's own scale. Same gating env vars (TEST_CLICKHOUSE_ADDR / CH_SCALE_SITE_ID /
// CH_SCALE_PG_DSN), same loadtest fixture, same READ-ONLY discipline (every Postgres call here is
// a SELECT through the real Client methods), and the same database.WithRelaxedDeadline oracle
// pattern the week-equivalence test uses: several per-card Postgres calls (GetCampaigns among
// them) individually exceed MediumQueryTimeout/SlowQueryTimeout against this specific
// Docker-contained fixture at 458k-row scale — a pre-existing characteristic of this loadtest
// Postgres, not a ClickHouse-side concern — so the oracle comparison below runs on a relaxed
// context rather than the request-path default.

// TestCHDashboardScaleFilteredEquivalence runs three representative filters — a single-value
// "is", a single-value "is_not", and a multi-value "is" — against the fixture's densest single
// day, comparing the filtered ClickHouse engine (chfilter.Compile wired through
// GetDashboardCHFiltered) against the real per-card Postgres build with the SAME filter passed to
// every per-card method (GetFilteredStatsForDateRange for the headline, since GetStatsForDateRange
// has no filtered variant; every dimension/page/campaign/goal method already takes filters
// directly). Same closed-day rollup trap as the unfiltered scale tests: rawOracleStart dodges it.
func TestCHDashboardScaleFilteredEquivalence(t *testing.T) {
	addr, siteID, pgDSN := scaleEnv(t)

	pgDB, err := sql.Open("postgres", pgDSN)
	if err != nil {
		t.Fatalf("open loadtest postgres: %v", err)
	}
	defer pgDB.Close()
	pg := database.NewClientFromDB(pgDB)

	cc, err := chdash.NewClient(context.Background(), scaleCHConfig(addr))
	if err != nil {
		t.Fatalf("chdash.NewClient: %v", err)
	}
	defer cc.Close()

	day := bruDate(2026, 9, 17) // same densest day as TestCHDashboardScaleEquivalence
	end := day.AddDate(0, 0, 1).Add(-time.Microsecond)
	rawOracleStart := day.Add(time.Nanosecond)

	cases := []struct {
		name    string
		filters []database.DimensionFilter
	}{
		{"device is mobile", []database.DimensionFilter{{Dimension: "device", Operator: "is", Values: []string{"mobile"}}}},
		{"browser is_not Chrome", []database.DimensionFilter{{Dimension: "browser", Operator: "is_not", Values: []string{"Chrome"}}}},
		{"country is [BE,NL]", []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE", "NL"}}}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			where, args, sessionScope, err := chfilter.Compile(tc.filters, rrTZ)
			if err != nil {
				t.Fatalf("chfilter.Compile: %v", err)
			}

			in := database.TodaySinglePassInput{
				SiteID: siteID, StartDate: day, EndDate: end, Timezone: rrTZ, Loc: rrLoc,
				SeriesEnd: end, Interval: "hour", Limit: 10,
				CountryLimit: 250, GoalsLimit: 100, HideUnknownLocations: false,
			}

			t0 := time.Now()
			dash, err := cc.GetDashboardCHFiltered(context.Background(), in, time.Now(), 2*time.Second, where, args, sessionScope)
			elapsed := time.Since(t0)
			if err != nil {
				t.Fatalf("GetDashboardCHFiltered: %v", err)
			}
			t.Logf("ClickHouse build (filtered %s, 458k-event day): %v (pageviews=%d visitors=%d)", tc.name, elapsed, dash.Stats.Pageviews, dash.Stats.Visitors)

			oracleCtx := database.WithRelaxedDeadline(context.Background(), 60*time.Second)
			p224vCompareEverythingFiltered(t, oracleCtx, pg, siteID, rawOracleStart, end, tc.filters, 10, 250, 100, dash)
			if !t.Failed() {
				t.Logf("verdict: every card agrees with the real per-card Postgres build, filtered (%s), at 458k-event scale (ClickHouse latency %v)", tc.name, elapsed)
			}
		})
	}
}

func scaleEnv(t *testing.T) (addr, siteID, pgDSN string) {
	t.Helper()
	addr = os.Getenv("TEST_CLICKHOUSE_ADDR")
	siteID = os.Getenv("CH_SCALE_SITE_ID")
	pgDSN = os.Getenv("CH_SCALE_PG_DSN")
	if addr == "" || siteID == "" || pgDSN == "" {
		t.Skip("TEST_CLICKHOUSE_ADDR / CH_SCALE_SITE_ID / CH_SCALE_PG_DSN not all set")
	}
	return addr, siteID, pgDSN
}

// scaleCHConfig fills the clickhouse-go auth fields from CLICKHOUSE_USERNAME/CLICKHOUSE_PASSWORD
// (the production env var names, config.go) when set, leaving them at the zero value
// (clickhouse-go's own "default", no password) when not, and the per-query memory cap from
// scaleMaxQueryMemoryBytes — so every scale test that builds its client here runs under the same
// cap the production engine applies when CLICKHOUSE_MAX_QUERY_MEMORY_BYTES is set.
func scaleCHConfig(addr string) chdash.Config {
	return chdash.Config{
		PreCutWatermark: precut.Watermark,
		Addr:            []string{addr}, Database: "default",
		Username: os.Getenv("CLICKHOUSE_USERNAME"), Password: os.Getenv("CLICKHOUSE_PASSWORD"),
		MaxOpenConns: 4, MaxIdleConns: 4, ConnMaxLifetime: time.Minute, DialTimeout: 5 * time.Second,
		MaxQueryMemoryBytes: scaleMaxQueryMemoryBytes(),
	}
}

// scaleMaxQueryMemoryBytes reads CLICKHOUSE_MAX_QUERY_MEMORY_BYTES, the env var config.go reads for
// the real engine's per-query cap. Unset or unparsable is 0, which withQuerySettings treats as "no
// cap" — the scale tests' behaviour before the cap existed. Set it to the production default
// (1073741824) to measure the scale shapes under the cap production enforces.
func scaleMaxQueryMemoryBytes() int64 {
	raw := os.Getenv("CLICKHOUSE_MAX_QUERY_MEMORY_BYTES")
	if raw == "" {
		return 0
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0
	}
	return v
}

// p224vCompareEverythingFiltered mirrors p224vCompareEverything card-for-card, with the same
// filter threaded through every per-card Postgres call (each already accepts one) and
// GetFilteredStatsForDateRange standing in for the headline, since GetStatsForDateRange has no
// filtered form.
func p224vCompareEverythingFiltered(t *testing.T, ctx context.Context, c *database.Client, siteID string,
	today, end time.Time, filters []database.DimensionFilter, limit, countryLimit, goalsLimit int,
	dash *database.TodayDashboard) {
	t.Helper()

	wantStats, err := c.GetFilteredStatsForDateRange(ctx, siteID, today, end, filters)
	if err != nil {
		t.Fatalf("GetFilteredStatsForDateRange: %v", err)
	}
	if dash.Stats.Pageviews != wantStats.Pageviews || dash.Stats.Visitors != wantStats.Visitors ||
		dash.Stats.BounceVisits != wantStats.BounceVisits || dash.Stats.DurationMeasuredVisits != wantStats.DurationMeasuredVisits ||
		dash.Stats.Visits != wantStats.Visits || dash.Stats.MeasuredVisits != wantStats.MeasuredVisits {
		t.Errorf("headline integers: ch=%+v per-card=%+v", dash.Stats, wantStats)
	}
	p224vExactFloats(t, "headline.bounce_rate", dash.Stats.BounceRate, wantStats.BounceRate)
	p224vFloatsClose(t, "headline.avg_scroll_depth", dash.Stats.AvgScrollDepth, wantStats.AvgScrollDepth)
	p224vFloatsClose(t, "headline.avg_duration", dash.Stats.AvgDuration, wantStats.AvgDuration)
	p224vFloatsClose(t, "headline.avg_visible_duration", dash.Stats.AvgVisibleDuration, wantStats.AvgVisibleDuration)

	wantSeries, err := c.GetTimeSeriesStats(ctx, siteID, today, end, "hour", filters, rrTZ)
	if err != nil {
		t.Fatalf("GetTimeSeriesStats: %v", err)
	}
	if len(dash.DailyStats) != len(wantSeries) {
		t.Fatalf("series: bucket count ch=%d per-card=%d", len(dash.DailyStats), len(wantSeries))
	}
	for i := range wantSeries {
		g, w := dash.DailyStats[i], wantSeries[i]
		if !g.Date.Equal(w.Date) || g.Pageviews != w.Pageviews || g.Visitors != w.Visitors {
			t.Errorf("series[%d]: ch=%+v per-card=%+v", i, g, w)
		}
	}

	wantScroll, err := c.GetScrollDepthDistribution(ctx, siteID, today, end, filters)
	if err != nil {
		t.Fatalf("GetScrollDepthDistribution: %v", err)
	}
	if (dash.ScrollDepth == nil) != (wantScroll == nil) {
		t.Errorf("scroll: ch=%+v per-card=%+v", dash.ScrollDepth, wantScroll)
	} else if dash.ScrollDepth != nil && *dash.ScrollDepth != *wantScroll {
		t.Errorf("scroll: ch=%+v per-card=%+v", dash.ScrollDepth, wantScroll)
	}

	wantReferrers, err := c.GetTopReferrers(ctx, siteID, today, end, limit, filters)
	if err != nil {
		t.Fatalf("GetTopReferrers: %v", err)
	}
	p224vCompareRankedSet(t, "referrer", p224vSetFromReferrers(dash.TopReferrers), p224vSetFromReferrers(wantReferrers))

	wantChannels, err := c.GetChannelStats(ctx, siteID, today, end, filters)
	if err != nil {
		t.Fatalf("GetChannelStats: %v", err)
	}
	p224vCompareRankedSet(t, "channel", p224vSetFromChannels(dash.Channels), p224vSetFromChannels(wantChannels))

	wantCountries, err := c.GetCountryStats(ctx, siteID, today, end, countryLimit, filters, false)
	if err != nil {
		t.Fatalf("GetCountryStats: %v", err)
	}
	p224vCompareRankedSet(t, "country", p224vSetFromCountries(dash.Countries), p224vSetFromCountries(wantCountries))

	wantBrowsers, err := c.GetBrowserStats(ctx, siteID, today, end, limit, filters)
	if err != nil {
		t.Fatalf("GetBrowserStats: %v", err)
	}
	p224vCompareRankedSet(t, "browser", p224vSetFromBrowsers(dash.Browsers), p224vSetFromBrowsers(wantBrowsers))

	wantOS, err := c.GetOSStats(ctx, siteID, today, end, limit, filters)
	if err != nil {
		t.Fatalf("GetOSStats: %v", err)
	}
	p224vCompareRankedSet(t, "os", p224vSetFromOS(dash.OS), p224vSetFromOS(wantOS))

	wantDevices, err := c.GetDeviceStats(ctx, siteID, today, end, limit, filters)
	if err != nil {
		t.Fatalf("GetDeviceStats: %v", err)
	}
	p224vCompareRankedSet(t, "device", p224vSetFromDevices(dash.Devices), p224vSetFromDevices(wantDevices))

	wantPages, err := c.GetTopPages(ctx, siteID, today, end, limit, filters)
	if err != nil {
		t.Fatalf("GetTopPages: %v", err)
	}
	p224vCompareRankedSet(t, "page", p224vSetFromPages(dash.TopPages), p224vSetFromPages(wantPages))

	wantEntry, err := c.GetEntryPages(ctx, siteID, today, end, limit, filters)
	if err != nil {
		t.Fatalf("GetEntryPages: %v", err)
	}
	p224vCompareRankedSet(t, "entry", p224vSetFromPathCounts(dash.EntryPages), p224vSetFromPathCounts(wantEntry))

	wantExit, err := c.GetExitPages(ctx, siteID, today, end, limit, filters)
	if err != nil {
		t.Fatalf("GetExitPages: %v", err)
	}
	p224vCompareRankedSet(t, "exit", p224vSetFromPathCounts(dash.ExitPages), p224vSetFromPathCounts(wantExit))

	wantCampaigns, err := c.GetCampaigns(ctx, siteID, today, end, limit, filters)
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
		t.Errorf("campaign: row count ch=%d per-card=%d", len(gotCamp), len(wantCamp))
	}
	for k, w := range wantCamp {
		g, ok := gotCamp[k]
		if !ok {
			t.Errorf("campaign: key %+v missing from ch", k)
			continue
		}
		if g.pv != w.pv || g.v != w.v {
			t.Errorf("campaign%+v: ch=(%d,%d) per-card=(%d,%d)", k, g.pv, g.v, w.pv, w.v)
		}
	}

	wantGoals, err := c.GetGoalCounts(ctx, siteID, today, end, goalsLimit, filters)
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
		t.Errorf("goal: row count ch=%d per-card=%d", len(gotGoals), len(wantGoalSet))
	}
	for k, w := range wantGoalSet {
		if g, ok := gotGoals[k]; !ok || g != w {
			t.Errorf("goal[%s]: ch=%v per-card=%v (present=%v)", k, gotGoals[k], w, ok)
		}
	}
}
