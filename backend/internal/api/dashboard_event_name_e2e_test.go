package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// event_name on the ClickHouse dashboard build (dashboard_engine_event_name.go).
// ══════════════════════════════════════════════════════════════════════════════════════════════
//
// The per-card Postgres build reads two populations: every pageview card takes the filters with
// event_name stripped, and only goals and campaigns take the full set. The raw ClickHouse build
// has one row source, so with event_name in the filter it used to drop every pageview before any
// card was computed: a dashboard filtered on event_name is signup answered 0 pageviews where the
// Postgres path answered 8 (measured on the lane fixture, 19-10-2026). The engine now runs the
// stripped set and the full set as two shared builds and merges the goal and campaign cards from
// the full one. The per-card Postgres build is the oracle, as in the filtered long-range lane;
// the ranges here are INSIDE DASHBOARD_CH_MAX_RANGE (745 h), because over it the Stage 1 gate still
// refuses event_name (chOverRangeFilteredEligible) and keeps the per-card path.

// evnSeed seeds flFixture() plus the sessions that make the event_name cases non-vacuous, inside
// both ranges the test reads (06-10 to 05-11-2025 and 29-10 to 05-11-2025): a second custom event
// ('download') in a session that also has pageviews and a utm source; a custom event carrying a
// utm source in a session with NO pageview (a campaign slice nothing can join to a visit); and
// pageviews with a utm source in a session that also fires a signup. The lane fixture has only
// 'signup', which would leave is_not, contains and not_contains comparing nothing.
func evnSeed(t *testing.T, db *database.Client) (orgID string, site *database.Site, ch *sql.DB, cc *chdash.Client) {
	t.Helper()
	wmPartitionsFrom(t, db, wmDay(2024, 11, 1))
	orgID, site = wmSite(t, db)
	fr := func(e wmEvent) wmEvent {
		e.country, e.city, e.region, e.language, e.timezone = "FR", "Paris", "Ile-de-France", "fr-FR", "Europe/Paris"
		e.browser, e.os, e.screen, e.device = "Safari", "iOS", "390x844", "mobile"
		return e
	}
	be := func(e wmEvent) wmEvent {
		e.country, e.city, e.region, e.language, e.timezone = "BE", "Brussels", "Brussels-Capital", "nl-BE", "Europe/Brussels"
		e.browser, e.os, e.screen = "Firefox", "Linux", "1920x1080"
		return e
	}
	extra := []wmEvent{
		// (a) pageviews, a download and a signup in one session, all carrying a utm source.
		fr(wmEvent{session: "evn-dl", visitor: "v-evn1", path: "/docs", utmSource: "newsletter", utmMedium: "email", utmCampaign: "autumn", at: wmAt(2025, 10, 30, 10, 0), engaged: wmF(40), scroll: wmI(50)}),
		fr(wmEvent{session: "evn-dl", visitor: "v-evn1", path: "/pricing", utmSource: "newsletter", utmMedium: "email", utmCampaign: "autumn", at: wmAt(2025, 10, 30, 10, 3), engaged: wmF(25), scroll: wmI(100)}),
		fr(wmEvent{session: "evn-dl", visitor: "v-evn1", name: "download", path: "/docs", utmSource: "newsletter", utmMedium: "email", utmCampaign: "autumn", at: wmAt(2025, 10, 30, 10, 4)}),
		fr(wmEvent{session: "evn-dl", visitor: "v-evn1", name: "signup", path: "/docs", utmSource: "newsletter", utmMedium: "email", utmCampaign: "autumn", at: wmAt(2025, 10, 30, 10, 5)}),
		// (b) a custom event with a utm source and no pageview anywhere in its session.
		be(wmEvent{session: "evn-nopv", visitor: "v-evn2", name: "download", path: "/files/guide.pdf", utmSource: "partner", utmMedium: "social", utmCampaign: "launch", at: wmAt(2025, 10, 31, 12, 0)}),
		// (c) utm pageviews and a signup in a session with no other custom event.
		be(wmEvent{session: "evn-su", visitor: "v-evn3", path: "/pricing", utmSource: "google", utmMedium: "cpc", utmCampaign: "summer", at: wmAt(2025, 11, 2, 9, 0), engaged: wmF(31)}),
		be(wmEvent{session: "evn-su", visitor: "v-evn3", path: "/docs", utmSource: "google", utmMedium: "cpc", utmCampaign: "summer", at: wmAt(2025, 11, 2, 9, 5), engaged: wmF(18), scroll: wmI(75)}),
		be(wmEvent{session: "evn-su", visitor: "v-evn3", name: "signup", path: "/docs", utmSource: "google", utmMedium: "cpc", utmCampaign: "summer", at: wmAt(2025, 11, 2, 9, 6)}),
		// A plain pageview-only session on /docs, so page is /docs + event_name is_not signup selects something.
		be(wmEvent{session: "evn-plain", visitor: "v-evn4", path: "/docs", at: wmAt(2025, 11, 3, 15, 0), engaged: wmF(12)}),
	}
	wmSeedEvents(t, db, site.ID, flFixture())
	wmSeedEvents(t, db, site.ID, extra)
	if _, err := db.DB().Exec(`UPDATE events SET utm_term = 'shoes', utm_content = 'banner'
		WHERE site_id = $1 AND session_id IN ($2, $3, $4)`, site.ID,
		"fl-goal-feb-"+site.ID[:8], "fl-camp-oct-"+site.ID[:8], "evn-dl-"+site.ID[:8]); err != nil {
		t.Fatalf("set utm_term/utm_content: %v", err)
	}
	ch, cc = wmClickHouse(t, db, site.ID)
	return orgID, site, ch, cc
}

// evnCases: event_name operators (is, is_not, contains, not_contains), a multi-value list, the
// pageview pseudo-event, event_name beside other filters, and a name nothing matches.
func evnCases() map[string][]database.DimensionFilter {
	return map[string][]database.DimensionFilter{
		"event_name is signup":                       {flF("event_name", "is", "signup")},
		"event_name is_not signup":                   {flF("event_name", "is_not", "signup")},
		"event_name is pageview":                     {flF("event_name", "is", "pageview")},
		"event_name contains sign":                   {flF("event_name", "contains", "sign")},
		"event_name not_contains sign":               {flF("event_name", "not_contains", "sign")},
		"event_name is signup or download":           {flF("event_name", "is", "signup", "download")},
		"page is /docs and event_name is signup":     {flF("page", "is", "/docs"), flF("event_name", "is", "signup")},
		"country is FR and event_name is_not signup": {flF("country", "is", "FR"), flF("event_name", "is_not", "signup")},
		"event_name matches nothing":                 {flF("event_name", "is", "no-such-event")},
	}
}

// TestDashboardEventNameFilterMatchesPerCardPostgres: the full dashboard response (every card,
// every row, in order; floats to 1e-9 relative) of a request naming event_name, served by the
// ClickHouse engine through the shared build (production) and the direct build, equals the
// per-card Postgres build, for every case of evnCases over a 31-day range (the day interval,
// 744 h, just inside the cap) and a 7-day range, both at the day interval. The
// per-card path never runs. One request goes through GET /dashboard, with event_name as the only
// filter (the stripped half is then the unfiltered build).
//
// MUTATION CHECKS: chEventNameSplit returning split=false (the build is the single full-filter
// population again: every pageview card is empty); mergeEventNameBuilds taking GoalCounts from the
// stripped build (the 'download' counts and the is_not cases differ); taking Campaigns from it
// (the sentinel-session rows and the pageview-predicate cases differ).
func TestDashboardEventNameFilterMatchesPerCardPostgres(t *testing.T) {
	wmResetEngines(t)
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	orgID, site, _, cc := evnSeed(t, db)
	dashboardCache, _, _ := newWarmerDeps(t)

	ranges := []struct {
		name       string
		start, end time.Time
		interval   string
	}{
		{"31 days", wmDay(2025, 10, 6), wmEndOfDay(2025, 11, 5), "day"},
		{"7 days", wmDay(2025, 10, 29), wmEndOfDay(2025, 11, 5), "day"},
	}
	cases := evnCases()
	served := 0
	for _, rg := range ranges {
		t.Run(rg.name, func(t *testing.T) {
			if rg.end.Sub(rg.start) > 745*time.Hour {
				t.Fatalf("fixture: %s is over DASHBOARD_CH_MAX_RANGE", rg.name)
			}
			for name, filters := range cases {
				t.Run(name, func(t *testing.T) {
					in := dashboardBuildInput{site: site, siteID: site.ID, startDate: rg.start, endDate: rg.end,
						interval: rg.interval, limit: 10, filters: filters}

					wmEngines(t, cc, "postgres")
					want, _, err := buildDashboardOnce(flOracleCtx(), db, dashboardCache, in)
					if err != nil {
						t.Fatalf("per-card Postgres build: %v", err)
					}
					evnOracleSanity(t, name, rg.name, want)

					for _, mode := range []string{"shared", "direct"} {
						wmEngines(t, cc, mode)
						perCard := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardPerCardRead))
						got, _, err := buildDashboardOnce(context.Background(), db, dashboardCache, in)
						if err != nil {
							t.Fatalf("%s: ClickHouse build: %v", mode, err)
						}
						if d := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardPerCardRead)) - perCard; d != 0 {
							t.Fatalf("%s: the per-card Postgres path ran (dashboard_per_card +%v)", mode, d)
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
	if served == 0 {
		t.Fatal("no case ran")
	}

	// The route end to end, event_name as the ONLY filter: the stripped half is the unfiltered
	// build, so the day series and the headline come from the path no filter ever touches.
	routeFilters := []database.DimensionFilter{flF("event_name", "is", "signup")}
	routeIn := dashboardBuildInput{site: site, siteID: site.ID, startDate: wmDay(2025, 10, 6), endDate: wmEndOfDay(2025, 11, 5),
		interval: "day", limit: 10, filters: routeFilters}
	wmEngines(t, cc, "postgres")
	routeWant, _, err := buildDashboardOnce(flOracleCtx(), db, dashboardCache, routeIn)
	if err != nil {
		t.Fatalf("route oracle: %v", err)
	}
	wmEngines(t, cc, "shared")
	perCard := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardPerCardRead))
	code, resp, body := wmGetDashboard(t, db, orgID, site.ID, "start_date=2025-10-06&end_date=2025-11-05&interval=day&limit=10&filters="+
		url.QueryEscape("v2:event_name|is|signup"))
	if code != http.StatusOK || resp.Stats == nil || routeWant.Stats == nil {
		t.Fatalf("GET /dashboard: %d, stats %+v: %s", code, resp.Stats, body)
	}
	if d := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardPerCardRead)) - perCard; d != 0 {
		t.Fatalf("GET /dashboard: the per-card Postgres path ran (dashboard_per_card +%v)", d)
	}
	if routeWant.Stats.Pageviews == 0 {
		t.Fatal("fixture: the route oracle has no pageviews")
	}
	// The route adds realtime and display names; the cards below are what the split decides.
	if got, want := evnRouteCards(t, &resp), evnRouteCards(t, routeWant); got != want {
		t.Fatalf("GET /dashboard differs from the per-card build:\n got  %s\n want %s", got, want)
	}
}

// evnRouteCards is the part of a response the event_name split decides, as comparable JSON: the
// headline, the series, the pages and the two cards read under the full filter.
func evnRouteCards(t *testing.T, r *DashboardResponse) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"stats": r.Stats, "daily": r.DailyStats, "top_pages": r.TopPages, "entry": r.EntryPages, "exit": r.ExitPages,
		"countries": r.Countries, "goal_counts": r.GoalCounts, "campaigns": r.Campaigns,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(b)
}

// evnOracleSanity makes a 0-versus-N disagreement real: the oracle itself must hold pageviews
// wherever the pageview cards ignore the filter, and goals and campaigns where the full filter
// selects them. Every case reads pageviews (the stripped set is a country/page filter at most).
func evnOracleSanity(t *testing.T, name, rangeName string, want *DashboardResponse) {
	t.Helper()
	if want.Stats == nil {
		t.Fatal("fixture: the oracle has no headline")
	}
	if want.Stats.Pageviews == 0 {
		t.Fatalf("fixture: the oracle has no pageviews for %q over %s (the pageview cards ignore event_name)", name, rangeName)
	}
	if len(want.TopPages) == 0 {
		t.Fatalf("fixture: the oracle has no top pages for %q over %s", name, rangeName)
	}
	switch name {
	case "event_name is signup", "event_name contains sign", "event_name is signup or download":
		if len(want.GoalCounts) == 0 {
			t.Fatalf("fixture: no goal counts for %q over %s", name, rangeName)
		}
		if len(want.Campaigns) == 0 {
			t.Fatalf("fixture: no campaigns for %q over %s", name, rangeName)
		}
		// The pageview predicate is false for 'signup', so no campaign row has a visit to rate.
		for _, c := range want.Campaigns {
			if c.BounceRate != nil || c.AvgDuration != nil {
				t.Fatalf("fixture: %q over %s: campaign %s has rates under a false pageview predicate", name, rangeName, c.Source)
			}
		}
	case "event_name is pageview":
		if len(want.GoalCounts) != 0 {
			t.Fatalf("fixture: %q has %d goal rows", name, len(want.GoalCounts))
		}
		rated := false
		for _, c := range want.Campaigns {
			rated = rated || c.BounceRate != nil
		}
		if !rated {
			t.Fatalf("fixture: %q over %s: no campaign row has a rate", name, rangeName)
		}
	case "event_name is_not signup", "event_name not_contains sign":
		if len(want.Campaigns) == 0 {
			t.Fatalf("fixture: no campaigns for %q over %s", name, rangeName)
		}
		hasDownload := false
		for _, g := range want.GoalCounts {
			hasDownload = hasDownload || g.EventName == "download"
		}
		if !hasDownload {
			t.Fatalf("fixture: %q over %s has no download goal row", name, rangeName)
		}
	case "event_name matches nothing":
		if len(want.GoalCounts) != 0 || len(want.Campaigns) != 0 {
			t.Fatalf("fixture: %q over %s has goals or campaigns", name, rangeName)
		}
	}
}
