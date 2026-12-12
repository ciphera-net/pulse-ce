package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// PUL-17 (ruling Q5, Stage 1) — filtered ranges over DASHBOARD_CH_MAX_RANGE on the raw build.
// ══════════════════════════════════════════════════════════════════════════════════════════════
//
// Design: an internal note A filtered range over
// the cap used to take the 21-query per-card Postgres path (dashboard_per_card) and every card
// reader of the same view its surface's Postgres leaf. Now the raw filtered ClickHouse build answers
// it when its scan guard (rows in range) and its filtered row guard (rows of qualifying sessions)
// admit it; either refusal keeps the Postgres path, counted. The per-card Postgres build is the
// oracle. These tests need Postgres AND ClickHouse (the writer and the restricted pulse_dashboard
// credentials) and run in .woodpecker/cdc-test.yml's chdash-equivalence step. Every site is a fresh
// UUID; nothing shared is truncated. The fixture helpers (wmSite, wmSeedEvents, wmClickHouse,
// wmEngines, wmJSONDiff) are dashboard_week_month_clickhouse_e2e_test.go's.

// flFixture is a Europe/Brussels site with a year of sparse history and the hard cases a filtered
// long range can disagree on: a spring-forward (30-03-2025) inside the hour-interval range and a
// fall-back (26-10-2025, events in both 02:xx hours) inside the others; a session with two visits;
// a visitor returning across months; twelve one-pageview FR paths tied at the dashboard's 10-row
// cut (so a country=FR filter cuts through the tie); excluded and convicted pageviews in every
// filtered population; goals and campaigns (utm_term and utm_content are set afterwards, by
// flSeed); events on either side of every range. Every supported filter dimension selects a
// non-empty, partial population of it.
func flFixture() []wmEvent {
	be := func(e wmEvent) wmEvent {
		e.country, e.city, e.region, e.language, e.timezone = "BE", "Brussels", "Brussels-Capital", "nl-BE", "Europe/Brussels"
		e.browser, e.os, e.screen = "Firefox", "Linux", "1920x1080"
		return e
	}
	fr := func(e wmEvent) wmEvent {
		e.country, e.city, e.region, e.language, e.timezone = "FR", "Paris", "Ile-de-France", "fr-FR", "Europe/Paris"
		e.browser, e.os, e.screen, e.device = "Safari", "iOS", "390x844", "mobile"
		return e
	}
	us := func(e wmEvent) wmEvent {
		e.country, e.city, e.region, e.language, e.timezone = "US", "New York", "New York", "en-US", "America/New_York"
		e.browser, e.os, e.screen = "Chrome", "Windows", "1366x768"
		return e
	}
	evs := []wmEvent{
		// Before every range, and after: never counted.
		be(wmEvent{session: "fl-before", visitor: "v-out1", path: "/before", at: wmAt(2024, 11, 1, 12, 0), engaged: wmF(5)}),
		us(wmEvent{session: "fl-after", visitor: "v-out2", path: "/after", at: wmAt(2025, 11, 7, 10, 0), engaged: wmF(5)}),

		// The year range only.
		fr(wmEvent{session: "fl-w1", visitor: "v-fr1", path: "/", referrer: "https://www.google.com/", at: wmAt(2024, 11, 20, 9, 0), engaged: wmF(30), scroll: wmI(50)}),
		fr(wmEvent{session: "fl-w1", visitor: "v-fr1", path: "/pricing", referrer: "https://www.google.com/", at: wmAt(2024, 11, 20, 9, 5), engaged: wmF(12), scroll: wmI(100)}),
		us(wmEvent{session: "fl-ret-dec", visitor: "v-ret", path: "/blog/one", referrer: "https://news.ycombinator.com/", at: wmAt(2024, 12, 3, 21, 0), engaged: wmF(80)}),
		be(wmEvent{session: "fl-two-visits", visitor: "v-be1", path: "/", at: wmAt(2025, 1, 15, 9, 0), engaged: wmF(20)}),
		be(wmEvent{session: "fl-two-visits", visitor: "v-be1", path: "/docs", at: wmAt(2025, 1, 15, 9, 45), engaged: wmF(35), scroll: wmI(25)}),
		us(wmEvent{session: "fl-goal-feb", visitor: "v-us1", path: "/pricing", utmSource: "newsletter", utmMedium: "email", utmCampaign: "autumn", at: wmAt(2025, 2, 10, 14, 0), engaged: wmF(44)}),
		us(wmEvent{session: "fl-goal-feb", visitor: "v-us1", name: "signup", path: "/pricing", utmSource: "newsletter", utmMedium: "email", utmCampaign: "autumn", at: wmAt(2025, 2, 10, 14, 2)}),

		// The hour-interval range (20-03 to 10-05-2025): spring-forward 30 Mar (02:00 -> 03:00).
		be(wmEvent{session: "fl-sf-1", visitor: "v-ret", path: "/", at: wmAt(2025, 3, 30, 1, 30), engaged: wmF(10)}),
		be(wmEvent{session: "fl-sf-2", visitor: "v-be2", path: "/docs", at: wmAt(2025, 3, 30, 3, 30), engaged: wmF(40), scroll: wmI(75)}),
		fr(wmEvent{session: "fl-sf-3", visitor: "v-fr2", path: "/", referrer: "https://www.google.com/", at: wmAt(2025, 3, 30, 3, 10), engaged: wmF(16)}),
		us(wmEvent{session: "fl-ret-apr", visitor: "v-ret", path: "/pricing", at: wmAt(2025, 4, 2, 16, 0), engaged: wmF(12)}),
		fr(wmEvent{session: "fl-cpc", visitor: "v-fr3", path: "/", referrer: "https://www.google.com/", utmSource: "google", utmMedium: "cpc", utmCampaign: "summer", at: wmAt(2025, 4, 15, 11, 0), engaged: wmF(22)}),
		fr(wmEvent{session: "fl-excl-apr", visitor: "v-x1", path: "/excluded-only", at: wmAt(2025, 4, 20, 12, 0), engaged: wmF(3), excluded: true}),
		us(wmEvent{session: "fl-conv-apr", visitor: "v-x2", path: "/convicted-only", at: wmAt(2025, 4, 21, 12, 0), engaged: wmF(3), convicted: true}),
		fr(wmEvent{session: "fl-goal-may", visitor: "v-fr4", path: "/docs", at: wmAt(2025, 5, 2, 10, 0), engaged: wmF(50)}),
		fr(wmEvent{session: "fl-goal-may", visitor: "v-fr4", name: "signup", path: "/docs", at: wmAt(2025, 5, 2, 10, 1)}),

		// Between the ranges, inside the year: the returning visitor with a goal.
		us(wmEvent{session: "fl-ret-jul", visitor: "v-ret", path: "/docs", at: wmAt(2025, 7, 1, 14, 0), engaged: wmF(50)}),
		us(wmEvent{session: "fl-ret-jul", visitor: "v-ret", name: "signup", path: "/docs", at: wmAt(2025, 7, 1, 14, 1)}),

		// The 36-day range (01-10 to 05-11-2025): fall-back 26 Oct, both 02:xx hours.
		be(wmEvent{session: "fl-fb-1", visitor: "v-be3", path: "/docs", at: time.Date(2025, 10, 26, 0, 15, 0, 0, time.UTC), engaged: wmF(19)}), // 02:15 CEST
		be(wmEvent{session: "fl-fb-2", visitor: "v-be4", path: "/", at: time.Date(2025, 10, 26, 1, 45, 0, 0, time.UTC), engaged: wmF(29)}),     // 02:45 CET
		fr(wmEvent{session: "fl-fb-3", visitor: "v-fr5", path: "/pricing", at: time.Date(2025, 10, 26, 1, 30, 0, 0, time.UTC), engaged: wmF(14)}),
		us(wmEvent{session: "fl-ret-oct", visitor: "v-ret", path: "/docs", referrer: "https://news.ycombinator.com/", at: wmAt(2025, 10, 10, 8, 0), engaged: wmF(33)}),
		us(wmEvent{session: "fl-ret-oct", visitor: "v-ret", name: "signup", path: "/docs", at: wmAt(2025, 10, 10, 8, 2)}),
		us(wmEvent{session: "fl-moves", visitor: "v-us2", path: "/moves", at: wmAt(2025, 10, 12, 13, 0), engaged: wmF(9)}),
		be(wmEvent{session: "fl-camp-oct", visitor: "v-be5", path: "/", utmSource: "newsletter", utmMedium: "email", utmCampaign: "autumn", at: wmAt(2025, 10, 15, 19, 0), engaged: wmF(33), scroll: wmI(75)}),
		be(wmEvent{session: "fl-camp-oct", visitor: "v-be5", path: "/pricing", utmSource: "newsletter", utmMedium: "email", utmCampaign: "autumn", at: wmAt(2025, 10, 15, 19, 4), engaged: wmF(21), scroll: wmI(50)}),
		be(wmEvent{session: "fl-excl-oct", visitor: "v-x3", path: "/excluded-only", at: wmAt(2025, 10, 20, 12, 0), engaged: wmF(3), excluded: true}),
		fr(wmEvent{session: "fl-conv-oct", visitor: "v-x4", path: "/convicted-only", at: wmAt(2025, 10, 21, 12, 0), engaged: wmF(3), convicted: true}),
		fr(wmEvent{session: "fl-last", visitor: "v-ret", path: "/", referrer: "https://www.bing.com/", at: wmAt(2025, 11, 5, 23, 30), engaged: wmF(8)}),
	}
	// Twelve one-pageview FR paths, one visitor each, before the 36-day range: tied at the 10-row cut.
	for i := 1; i <= 12; i++ {
		evs = append(evs, fr(wmEvent{session: fmt.Sprintf("fl-tie-%02d", i), visitor: fmt.Sprintf("v-tie-%02d", i),
			path: fmt.Sprintf("/tie/%02d", i), at: wmAt(2025, 9, 1+i, 10, 0), engaged: wmF(float64(i))}))
	}
	return evs
}

// flSeed seeds the fixture in Postgres, sets utm_term/utm_content on the campaign sessions (the
// shared event struct has no field for them), copies everything into ClickHouse, and returns the
// writer connection and a pulse_dashboard client.
func flSeed(t *testing.T, db *database.Client) (orgID string, site *database.Site, ch *sql.DB, cc *chdash.Client) {
	t.Helper()
	wmPartitionsFrom(t, db, wmDay(2024, 11, 1))
	orgID, site = wmSite(t, db)
	wmSeedEvents(t, db, site.ID, flFixture())
	if _, err := db.DB().Exec(`UPDATE events SET utm_term = 'shoes', utm_content = 'banner'
		WHERE site_id = $1 AND session_id IN ($2, $3)`, site.ID, "fl-goal-feb-"+site.ID[:8], "fl-camp-oct-"+site.ID[:8]); err != nil {
		t.Fatalf("set utm_term/utm_content: %v", err)
	}
	ch, cc = wmClickHouse(t, db, site.ID)
	return orgID, site, ch, cc
}

// flMoveNewerVersion changes the country of the fl-moves pageview from US to FR in Postgres and
// writes that change to ClickHouse as a NEWER row version (_version 2) beside the original, with
// merges stopped so the two versions stay unmerged: only `FINAL` makes ClickHouse agree with
// Postgres on every country filter (US must not count it, FR must).
func flMoveNewerVersion(t *testing.T, db *database.Client, ch *sql.DB, siteID string) {
	t.Helper()
	ctx := context.Background()
	if _, err := ch.ExecContext(ctx, `SYSTEM STOP MERGES pulse.events`); err != nil {
		t.Fatalf("stop merges: %v", err)
	}
	t.Cleanup(func() { _, _ = ch.ExecContext(context.Background(), `SYSTEM START MERGES pulse.events`) })
	session := "fl-moves-" + siteID[:8]
	res, err := db.DB().ExecContext(ctx, `UPDATE events SET country = 'FR', city = 'Paris', region = 'Ile-de-France'
		WHERE site_id = $1 AND session_id = $2`, siteID, session)
	if err != nil {
		t.Fatalf("move the row in postgres: %v", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("moved %d rows in postgres, want 1", n)
	}
	if _, err := ch.ExecContext(ctx, `INSERT INTO pulse.events
		SELECT * REPLACE ('FR' AS country, 'Paris' AS city, 'Ile-de-France' AS region, toUInt64(2) AS _version)
		FROM pulse.events WHERE site_id = {site_id:UUID} AND session_id = {session:String} AND _version = 1`,
		chdriver.Named("site_id", siteID), chdriver.Named("session", session)); err != nil {
		t.Fatalf("write the newer version to clickhouse: %v", err)
	}
	var versions uint64
	if err := ch.QueryRowContext(ctx, `SELECT count() FROM pulse.events WHERE site_id = {site_id:UUID} AND session_id = {session:String}`,
		chdriver.Named("site_id", siteID), chdriver.Named("session", session)).Scan(&versions); err != nil || versions != 2 {
		t.Fatalf("clickhouse holds %d unmerged versions of the moved row (err %v), want 2", versions, err)
	}
}

// flDropSpringForwardPhantom removes, from a Postgres HOUR series, the empty bucket its wall-clock
// hour grid adds on a spring-forward night: the 02:00 no instant maps to, which renders as the same
// instant as the real 03:00 bucket after it. That is the documented, by-design difference between
// the engines (internal/database/chdash_hour_series_dst_test.go: the raw build walks real hours, 23
// on that night; Postgres generates 24 wall-clock hours) — every other bucket must agree. want is
// how many such buckets the range must contain, so a fixture that stops crossing a spring-forward,
// or a Postgres series that stops adding the bucket, fails here instead of passing vacuously.
func flDropSpringForwardPhantom(t *testing.T, rows []*database.DailyStat, want int) []*database.DailyStat {
	t.Helper()
	out := make([]*database.DailyStat, 0, len(rows))
	dropped := 0
	for i, r := range rows {
		if i+1 < len(rows) && r.Date.Equal(rows[i+1].Date) && r.Pageviews == 0 && r.Visitors == 0 {
			dropped++
			continue
		}
		out = append(out, r)
	}
	if dropped != want {
		t.Fatalf("fixture: %d spring-forward phantom hour bucket(s) in the Postgres series, want %d", dropped, want)
	}
	return out
}

// flEngines is wmEngines plus Stage 1's scan budget.
func flEngines(t *testing.T, cc *chdash.Client, mode string, budget int64) {
	t.Helper()
	wmEngines(t, cc, mode)
	SetDashboardCHFilteredMaxScanRows(budget)
	t.Cleanup(func() { SetDashboardCHFilteredMaxScanRows(0) })
}

func flF(dim, op string, values ...string) database.DimensionFilter {
	return database.DimensionFilter{Dimension: dim, Operator: op, Values: values}
}

// flFilterCases: every supported filter dimension but event_name, every operator, a multi-value
// list, a combination and a filter that matches nothing. event_name is refused by the Stage 1 gate
// (chOverRangeFilteredEligible's own doc comment: over the cap its stripped half would be an
// unfiltered over-range build) and is proven to keep the per-card path by
// TestDashboardFilteredLongRangeGuardsKeepThePerCardPath; inside the cap it is answered by the
// two-build split and proven by TestDashboardEventNameFilterMatchesPerCardPostgres.
func flFilterCases() map[string][]database.DimensionFilter {
	return map[string][]database.DimensionFilter{
		"page is":                    {flF("page", "is", "/pricing")},
		"page contains":              {flF("page", "contains", "/tie/")},
		"page not_contains":          {flF("page", "not_contains", "/docs")},
		"referrer is":                {flF("referrer", "is", "https://news.ycombinator.com/")},
		"channel is":                 {flF("channel", "is", "Organic Search")},
		"country is":                 {flF("country", "is", "FR")},
		"country is US":              {flF("country", "is", "US")},
		"country is_not":             {flF("country", "is_not", "US")},
		"country is BE or FR":        {flF("country", "is", "BE", "FR")},
		"city is":                    {flF("city", "is", "Paris")},
		"region is":                  {flF("region", "is", "Brussels-Capital")},
		"browser is":                 {flF("browser", "is", "Safari")},
		"os is":                      {flF("os", "is", "iOS")},
		"device is":                  {flF("device", "is", "mobile")},
		"screen_resolution is":       {flF("screen_resolution", "is", "390x844")},
		"utm_source is":              {flF("utm_source", "is", "newsletter")},
		"utm_medium is":              {flF("utm_medium", "is", "email")},
		"utm_campaign is":            {flF("utm_campaign", "is", "autumn")},
		"utm_term is":                {flF("utm_term", "is", "shoes")},
		"utm_content contains":       {flF("utm_content", "contains", "ban")},
		"language is":                {flF("language", "is", "fr-FR")},
		"timezone is":                {flF("timezone", "is", "America/New_York")},
		"country and device":         {flF("country", "is", "BE"), flF("device", "is", "desktop")},
		"no match (empty result)":    {flF("country", "is", "JP")},
		"referrer is_not, os is_not": {flF("referrer", "is_not", "https://www.google.com/"), flF("os", "is_not", "Linux")},
	}
}

// flOracleCtx is the context the per-card POSTGRES ORACLE builds under: a test-only floor on every
// query's own deadline (database.WithRelaxedDeadline, the mechanism the chdash scale suites give
// their oracles), never applied to the ClickHouse build under test.
//
// WHY (11-10-2026, cdc-test chdash-equivalence on PR pipeline 2664): the per-card build runs ~21
// Postgres reads at once, each under its production deadline (the realtime count's is
// FastQueryTimeout, 3 s). On a CI node running several pipelines that Postgres is CPU-starved, one
// of those reads ("get realtime visitors count") hit its deadline, and the oracle build failed with
// "pq: canceling statement due to user request" before anything was compared. The oracle exists to
// produce the right numbers, not to meet a latency budget; the ClickHouse side keeps the production
// budgets, so this cannot hide a slow engine.
func flOracleCtx() context.Context {
	return database.WithRelaxedDeadline(context.Background(), 60*time.Second)
}

// TestDashboardFilteredLongRangeMatchesPerCardPostgres: the full dashboard response (every card,
// every row, in order; floats to 1e-9 relative) of a FILTERED range over DASHBOARD_CH_MAX_RANGE,
// served by the raw ClickHouse build, equals the per-card Postgres build, for every filter of
// flFilterCases over a 36-day range across a fall-back, a 365-day range, and a 52-day range at the
// HOUR interval across a spring-forward (with the engines' one documented hour-grid difference
// removed, flDropSpringForwardPhantom), through the shared build (production) and the direct build,
// with a newer, unmerged row version that only FINAL resolves. The per-card path never runs.
//
// MUTATION CHECKS (doc §7): drop chDashboardFilteredOverRangeEligible from buildDashboardOnce (every
// ClickHouse run takes the per-card path: dashboard_per_card moves); keep returning
// errSharedBuildOverRange for a filtered over-range build (same, through the counted fallback).
func TestDashboardFilteredLongRangeMatchesPerCardPostgres(t *testing.T) {
	wmResetEngines(t)
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	_, site, ch, cc := flSeed(t, db)
	flMoveNewerVersion(t, db, ch, site.ID)
	dashboardCache, _, _ := newWarmerDeps(t)

	ranges := []struct {
		name       string
		start, end time.Time
		interval   string
		filters    map[string][]database.DimensionFilter
	}{
		{"36 days, fall-back", wmDay(2025, 10, 1), wmEndOfDay(2025, 11, 5), "day", flFilterCases()},
		{"365 days", wmDay(2024, 11, 6), wmEndOfDay(2025, 11, 5), "day", flFilterCases()},
		{"52 days at the hour, spring-forward", wmDay(2025, 3, 20), wmEndOfDay(2025, 5, 10), "hour", map[string][]database.DimensionFilter{
			"country is BE or FR": {flF("country", "is", "BE", "FR")},
			"channel is":          {flF("channel", "is", "Organic Search")},
			"utm_medium is":       {flF("utm_medium", "is", "cpc")},
			"page not_contains":   {flF("page", "not_contains", "/docs")},
		}},
	}
	served := 0
	for _, rg := range ranges {
		t.Run(rg.name, func(t *testing.T) {
			if rg.end.Sub(rg.start) <= 745*time.Hour {
				t.Fatalf("fixture: %s is inside DASHBOARD_CH_MAX_RANGE", rg.name)
			}
			for name, filters := range rg.filters {
				t.Run(name, func(t *testing.T) {
					in := dashboardBuildInput{site: site, siteID: site.ID, startDate: rg.start, endDate: rg.end,
						interval: rg.interval, limit: 10, filters: filters}

					flEngines(t, cc, "postgres", 0)
					want, _, err := buildDashboardOnce(flOracleCtx(), db, dashboardCache, in)
					if err != nil {
						t.Fatalf("per-card Postgres build: %v", err)
					}
					if rg.interval == "hour" {
						want.DailyStats = flDropSpringForwardPhantom(t, want.DailyStats, 1)
					}
					for _, p := range want.TopPages {
						if p.Path == "/excluded-only" || p.Path == "/convicted-only" || p.Path == "/before" || p.Path == "/after" {
							t.Fatalf("fixture: %s is counted by the oracle", p.Path)
						}
					}

					for _, mode := range []string{"shared", "direct"} {
						flEngines(t, cc, mode, 10_000_000)
						perCard := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardPerCardRead))
						overBudget := testutil.ToFloat64(metrics.DashboardEngineFallbackTotal.WithLabelValues("filtered_over_budget"))
						got, _, err := buildDashboardOnce(context.Background(), db, dashboardCache, in)
						if err != nil {
							t.Fatalf("%s: ClickHouse build: %v", mode, err)
						}
						if d := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardPerCardRead)) - perCard; d != 0 {
							t.Fatalf("%s: the per-card Postgres path ran (dashboard_per_card +%v)", mode, d)
						}
						if d := testutil.ToFloat64(metrics.DashboardEngineFallbackTotal.WithLabelValues("filtered_over_budget")) - overBudget; d != 0 {
							t.Fatalf("%s: a guard refused the build (filtered_over_budget +%v)", mode, d)
						}
						if diffs := wmJSONDiff(got, want); len(diffs) > 0 {
							t.Fatalf("%s: the ClickHouse response differs from the per-card Postgres build in %d place(s):\n  %s",
								mode, len(diffs), strings.Join(diffs, "\n  "))
						}
					}
					served++
				})
			}
		})
	}

	// Fixture sanity on the oracle, so the passes above compared something.
	flEngines(t, cc, "postgres", 0)
	check := func(name string, start, end time.Time, interval string, filters []database.DimensionFilter, assert func(*DashboardResponse) string) {
		t.Helper()
		resp, _, err := buildDashboardOnce(flOracleCtx(), db, dashboardCache, dashboardBuildInput{site: site, siteID: site.ID,
			startDate: start, endDate: end, interval: interval, limit: 10, filters: filters})
		if err != nil {
			t.Fatalf("fixture %s: %v", name, err)
		}
		if msg := assert(resp); msg != "" {
			t.Fatalf("fixture %s: %s", name, msg)
		}
	}
	check("ties", wmDay(2024, 11, 6), wmEndOfDay(2025, 11, 5), "day", []database.DimensionFilter{flF("country", "is", "FR")}, func(r *DashboardResponse) string {
		if len(r.TopPages) != 10 || r.TopPages[9].Pageviews != 1 {
			return "the FR top pages do not cut through the one-pageview tie"
		}
		return ""
	})
	check("empty", wmDay(2024, 11, 6), wmEndOfDay(2025, 11, 5), "day", []database.DimensionFilter{flF("country", "is", "JP")}, func(r *DashboardResponse) string {
		if r.Stats == nil || r.Stats.Pageviews != 0 || len(r.TopPages) != 0 {
			return "the JP filter is not empty"
		}
		return ""
	})
	check("newer version", wmDay(2025, 10, 1), wmEndOfDay(2025, 11, 5), "day", []database.DimensionFilter{flF("country", "is", "FR")}, func(r *DashboardResponse) string {
		if !containsPath(r.TopPages, "/moves") {
			return "the moved row is not FR in the oracle"
		}
		return ""
	})
	check("fall-back hours", wmDay(2025, 10, 1), wmEndOfDay(2025, 11, 5), "day", []database.DimensionFilter{flF("country", "is", "BE")}, func(r *DashboardResponse) string {
		if r.Stats == nil || r.Stats.Pageviews < 4 {
			return "the BE population misses the fall-back rows"
		}
		return ""
	})
	if served == 0 {
		t.Fatal("no case ran")
	}
}

// TestDashboardFilteredLongRangeGuardsKeepThePerCardPath: a filtered range over the cap that a
// guard refuses keeps the per-card Postgres path — answered (200, equal to the oracle) and counted
// on dashboard_per_card and pulse_dashboard_engine_fallback_total{filtered_over_budget} — for the
// scan guard (rows in range over DASHBOARD_CH_FILTERED_MAX_SCAN_ROWS) and for the filtered row guard
// (qualifying sessions over DASHBOARD_CH_MAX_ROWS), never a 422 or a 500. With the budget off the
// shape is ineligible as before (no guard runs). An event_name filter and a filtered week-interval
// range ("All time" past a year) stay on the per-card path with the budget on.
//
// MUTATION CHECKS: buildDashboardOnce returning the guard's error instead of falling to the per-card
// path (the request fails); filteredOverRangeBuildError returning err unchanged (the row-guard case
// fails with a 422-class error); dropping the scan guard (the scan case is served by ClickHouse:
// filtered_over_budget does not move); dropping the event_name refusal from
// chOverRangeFilteredEligible (the event_name answers lose every pageview card).
func TestDashboardFilteredLongRangeGuardsKeepThePerCardPath(t *testing.T) {
	wmResetEngines(t)
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	orgID, site, _, cc := flSeed(t, db)
	dashboardCache, _, _ := newWarmerDeps(t)
	filters := []database.DimensionFilter{flF("country", "is", "BE", "FR")}
	in := dashboardBuildInput{site: site, siteID: site.ID, startDate: wmDay(2024, 11, 6), endDate: wmEndOfDay(2025, 11, 5),
		interval: "day", limit: 10, filters: filters}

	flEngines(t, cc, "postgres", 0)
	want, _, err := buildDashboardOnce(context.Background(), db, dashboardCache, in)
	if err != nil {
		t.Fatalf("per-card Postgres build: %v", err)
	}

	expectPerCard := func(name string, wantOverBudget float64) {
		t.Helper()
		perCard := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardPerCardRead))
		overBudget := testutil.ToFloat64(metrics.DashboardEngineFallbackTotal.WithLabelValues("filtered_over_budget"))
		got, _, err := buildDashboardOnce(context.Background(), db, dashboardCache, in)
		if err != nil {
			t.Fatalf("%s: the request failed (%v), want the per-card answer", name, err)
		}
		if d := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardPerCardRead)) - perCard; d != 1 {
			t.Fatalf("%s: dashboard_per_card +%v, want +1", name, d)
		}
		if d := testutil.ToFloat64(metrics.DashboardEngineFallbackTotal.WithLabelValues("filtered_over_budget")) - overBudget; d != wantOverBudget {
			t.Fatalf("%s: filtered_over_budget +%v, want +%v", name, d, wantOverBudget)
		}
		if diffs := wmJSONDiff(got, want); len(diffs) > 0 {
			t.Fatalf("%s: the per-card answer differs from the oracle:\n  %s", name, strings.Join(diffs, "\n  "))
		}
	}

	// 1. The scan guard: the site's rows in range exceed a budget of 5.
	flEngines(t, cc, "shared", 5)
	expectPerCard("scan guard", 1)

	// 2. The filtered row guard: a client capped at 3 rows in qualifying sessions.
	chAddr, _, _, dashUser, dashPass := e2eCHEnv(t)
	small, err := chdash.NewClient(context.Background(), chdash.Config{PreCutWatermark: precut.Watermark, Addr: []string{chAddr}, Database: "pulse",
		Username: dashUser, Password: dashPass, MaxOpenConns: 2, MaxIdleConns: 2, ConnMaxLifetime: time.Minute,
		DialTimeout: 10 * time.Second, MaxRows: 3})
	if err != nil {
		t.Fatalf("chdash.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = small.Close() })
	small.StartAvailabilityProbe(25*time.Millisecond, 2*time.Second)
	for deadline := time.Now().Add(5 * time.Second); !small.Available() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	flEngines(t, small, "shared", 10_000_000)
	expectPerCard("row guard", 1)

	// 3. Budget off: the shape is ineligible, as before Stage 1; no guard runs.
	flEngines(t, cc, "shared", 0)
	expectPerCard("budget off", 0)

	// 4. With the budget on and room to spare, ClickHouse answers (the equivalence test proves the
	// numbers; this proves the same request leaves the per-card path).
	flEngines(t, cc, "shared", 10_000_000)
	perCard := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardPerCardRead))
	if _, _, err := buildDashboardOnce(context.Background(), db, dashboardCache, in); err != nil {
		t.Fatalf("budget on: %v", err)
	}
	if d := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardPerCardRead)) - perCard; d != 0 {
		t.Fatalf("budget on: dashboard_per_card +%v, want +0", d)
	}

	// 5. An event_name filter over the cap: the gate refuses it (the one raw build would empty every
	// pageview card, and the two-build split that fixes that inside the cap needs an unfiltered
	// over-range half, which only per-day state may answer), so the exact per-card path answers,
	// counted, with no guard involved.
	for _, evFilters := range [][]database.DimensionFilter{
		{flF("event_name", "is", "signup")},
		{flF("page", "is", "/docs"), flF("event_name", "is", "signup")},
	} {
		evIn := in
		evIn.filters = evFilters
		flEngines(t, cc, "postgres", 0)
		evWant, _, err := buildDashboardOnce(context.Background(), db, dashboardCache, evIn)
		if err != nil {
			t.Fatalf("event_name oracle: %v", err)
		}
		if evWant.Stats == nil || evWant.Stats.Pageviews == 0 {
			t.Fatal("fixture: the event_name oracle has no pageviews (the pageview cards ignore event_name)")
		}
		flEngines(t, cc, "shared", 10_000_000)
		perCard = testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardPerCardRead))
		evGot, _, err := buildDashboardOnce(context.Background(), db, dashboardCache, evIn)
		if err != nil {
			t.Fatalf("event_name: %v", err)
		}
		if d := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardPerCardRead)) - perCard; d != 1 {
			t.Fatalf("event_name: dashboard_per_card +%v, want +1", d)
		}
		if diffs := wmJSONDiff(evGot, evWant); len(diffs) > 0 {
			t.Fatalf("event_name: the answer differs from the oracle:\n  %s", strings.Join(diffs, "\n  "))
		}
	}

	// 6. A filtered week interval ("All time" past a year): no week series in the raw statement, so
	// the per-card path, counted, with no guard involved.
	weekIn := in
	weekIn.startDate, weekIn.interval = wmDay(2024, 10, 1), "week"
	if database.LongRangeInterval(weekIn.startDate, weekIn.endDate) != "week" {
		t.Fatal("fixture: the week range does not resolve to weeks")
	}
	perCard = testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardPerCardRead))
	if _, _, err := buildDashboardOnce(context.Background(), db, dashboardCache, weekIn); err != nil {
		t.Fatalf("week: %v", err)
	}
	if d := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardPerCardRead)) - perCard; d != 1 {
		t.Fatalf("week: dashboard_per_card +%v, want +1", d)
	}

	// 7. The route end to end: GET /dashboard with the filter answers 200 from ClickHouse.
	code, resp, body := wmGetDashboard(t, db, orgID, site.ID, "start_date=2024-11-06&end_date=2025-11-05&interval=day&limit=10&filters="+
		url.QueryEscape("v2:country|is|BE;FR"))
	if code != http.StatusOK || resp.Stats == nil || resp.Stats.Pageviews != want.Stats.Pageviews {
		t.Fatalf("GET /dashboard: %d, stats %+v, want 200 with %d pageviews: %s", code, resp.Stats, want.Stats.Pageviews, body)
	}
}

// flCardRoute is one card reader of a filtered long-range view, mounted as production mounts it.
type flCardRoute struct {
	surface string
	path    string
	handler func(*database.Client) gin.HandlerFunc
	query   string
}

func flCardRoutes() []flCardRoute {
	return []flCardRoute{
		{CHStatsSurface, "/sites/:id/stats", func(db *database.Client) gin.HandlerFunc { return GetStatsHandler(db) }, ""},
		{CHSeriesSurface, "/sites/:id/daily", GetDailyStatsHandler, "&interval=day"},
		{CHListsSurface, "/sites/:id/pages", GetTopPagesHandler, "&limit=10"},
		{CHListsSurface, "/sites/:id/countries", GetCountriesHandler, "&limit=250"},
		{CHGoalsSurface, "/sites/:id/goals/stats", GetGoalStatsHandler, "&limit=20"},
	}
}

func flGetCard(t *testing.T, db *database.Client, orgID, siteID string, rt flCardRoute, query string) (int, string) {
	t.Helper()
	r := gin.New()
	r.Use(setOrg(orgID))
	r.GET(rt.path, rt.handler(db))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, strings.Replace(rt.path, ":id", siteID, 1)+"?"+query+rt.query, nil))
	return w.Code, w.Body.String()
}

// flCardRouter turns the four card surfaces on for the router, over cc.
func flCardRouter(t *testing.T, cc *chdash.Client) {
	t.Helper()
	rc := chread.NewClient(chread.Config{
		Client: cc,
		Surfaces: map[string]config.CHReadMode{
			CHStatsSurface: config.CHReadOn, CHSeriesSurface: config.CHReadOn,
			CHListsSurface: config.CHReadOn, CHGoalsSurface: config.CHReadOn,
		},
	})
	database.SetCHReadModeResolver(rc)
	SetCHReadRouterClient(rc)
}

// flJSONEqual compares two response bodies as JSON values.
func flJSONEqual(a, b string) bool {
	var av, bv any
	if json.Unmarshal([]byte(a), &av) != nil || json.Unmarshal([]byte(b), &bv) != nil {
		return false
	}
	ab, _ := json.Marshal(av)
	bb, _ := json.Marshal(bv)
	return string(ab) == string(bb)
}

// TestFilteredLongRangeCardReadsAreServedByClickHouse: the card readers of a filtered long-range
// view (stats, the daily series, a page list, a country list, goals) are answered by ClickHouse
// through the router (pulse_analytics_read_total{engine="clickhouse",result="ok"} +1, ineligible
// +0) with the same body the Postgres leaf returns; and with a scan budget the site exceeds, by
// the Postgres leaf, counted on pulse_analytics_read_fallback_total{reason="filtered_over_budget"},
// never an error.
//
// MUTATION CHECKS: drop chOverRangeFilteredEligible from a surface's gate (that route is counted
// ineligible, never reaching ClickHouse); drop "filtered_over_budget" from routeRead's
// not-a-failure branch (the over-budget reads fail with 500).
func TestFilteredLongRangeCardReadsAreServedByClickHouse(t *testing.T) {
	wmResetEngines(t)
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	orgID, site, _, cc := flSeed(t, db)
	query := "start_date=2024-11-06&end_date=2025-11-05&filters=" + url.QueryEscape("v2:country|is|BE;FR")

	for _, rt := range flCardRoutes() {
		t.Run(rt.path, func(t *testing.T) {
			// The oracle: the Postgres leaf, engine off, no router.
			flEngines(t, cc, "postgres", 0)
			database.SetCHReadModeResolver(nil)
			SetCHReadRouterClient(nil)
			pgCode, pgBody := flGetCard(t, db, orgID, site.ID, rt, query)
			if pgCode != http.StatusOK {
				t.Fatalf("postgres: %d %s", pgCode, pgBody)
			}

			flEngines(t, cc, "shared", 10_000_000)
			flCardRouter(t, cc)
			ok := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(rt.surface, "clickhouse", "ok"))
			inel := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(rt.surface))
			chCode, chBody := flGetCard(t, db, orgID, site.ID, rt, query)
			if chCode != http.StatusOK {
				t.Fatalf("clickhouse: %d %s", chCode, chBody)
			}
			if d := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(rt.surface, "clickhouse", "ok")) - ok; d != 1 {
				t.Fatalf("clickhouse ok +%v, want +1 (ineligible +%v)", d,
					testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(rt.surface))-inel)
			}
			if !flJSONEqual(chBody, pgBody) {
				t.Fatalf("the ClickHouse body differs from the Postgres leaf's:\n  ch: %s\n  pg: %s", chBody, pgBody)
			}

			// Over the scan budget: the Postgres leaf, counted as filtered_over_budget, same body.
			flEngines(t, cc, "shared", 5)
			flCardRouter(t, cc)
			fb := testutil.ToFloat64(metrics.AnalyticsReadFallbackTotal.WithLabelValues(rt.surface, "filtered_over_budget"))
			obCode, obBody := flGetCard(t, db, orgID, site.ID, rt, query)
			if obCode != http.StatusOK {
				t.Fatalf("over budget: %d %s, want the Postgres leaf's answer", obCode, obBody)
			}
			if d := testutil.ToFloat64(metrics.AnalyticsReadFallbackTotal.WithLabelValues(rt.surface, "filtered_over_budget")) - fb; d != 1 {
				t.Fatalf("over budget: filtered_over_budget +%v, want +1", d)
			}
			if !flJSONEqual(obBody, pgBody) {
				t.Fatalf("over budget: the body differs from the Postgres leaf's:\n  got: %s\n  pg:  %s", obBody, pgBody)
			}
		})
	}
}
