package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// PULSE-236 B5 — GET /sites/overview reads its daily visitors from ClickHouse through the router
// under CH_READ_SITE_LIST, and only then. statsE2ESetup seeds one pageview in both engines; a
// ClickHouse-ONLY marker pageview adds a second visitor that only ClickHouse can count. With the
// flag off the Postgres leaf counts raw events (database.GetDailyVisitorsBatch), which hold the
// shared pageview and not the marker: 1 visitor today, counted as a Postgres read; on, the
// dashboard's own count for today: both pageviews' visitors, counted as a ClickHouse read.
// Exactness per day is TestSiteListVisitorsEqualsTheDashboardPerDay's job; this proves the WIRING.
// Mutation checks: calling db.GetDailyVisitorsBatch directly in the handler fails the "on" case;
// calling the ClickHouse arm whatever the mode fails the "off" case.
func TestSiteListRoutesThroughClickHouse(t *testing.T) {
	statsE2EResetRouter(t)
	db, orgID, siteID, cc, _ := statsE2ESetup(t, 0)
	chAddr, writerUser, writerPass, _, _ := e2eCHEnv(t)
	ch := e2eCHRawConn(t, chAddr, writerUser, writerPass)
	e2eInsertCHOnlyEvent(t, context.Background(), ch, siteID, "pulse-b5-chonly-"+siteID, "/pulse-b5-site-list-chonly")

	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "clickhouse", Client: cc, CHTimeout: 5 * time.Second, WatermarkBudget: time.Second})
	install := func(surfaces map[string]config.CHReadMode) {
		router := chread.NewClient(chread.Config{Client: cc, Surfaces: surfaces})
		database.SetCHReadModeResolver(router)
		SetCHReadRouterClient(router)
	}
	today := func() int {
		t.Helper()
		code, sites, _ := getOverview(t, overviewRouter(db, orgID, ""))
		if code != http.StatusOK {
			t.Fatalf("GET /sites/overview: status %d", code)
		}
		for _, s := range sites {
			if s.SiteID == siteID {
				return s.VisitorsToday
			}
		}
		t.Fatalf("site %s missing from the overview", siteID)
		return 0
	}

	install(map[string]config.CHReadMode{})
	pgBefore := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(CHSiteListSurface, "postgres", "ok"))
	if got := today(); got != 1 {
		t.Fatalf("CH_READ_SITE_LIST off: visitors_today = %d, want 1 (the shared pageview; Postgres never holds the ClickHouse-only marker)", got)
	}
	if after := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(CHSiteListSurface, "postgres", "ok")); after <= pgBefore {
		t.Fatal("pulse_analytics_read_total{surface=site_list,engine=postgres,result=ok} did not rise")
	}

	install(map[string]config.CHReadMode{CHSiteListSurface: config.CHReadOn})
	before := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(CHSiteListSurface, "clickhouse", "ok"))
	if got := today(); got != 2 {
		t.Fatalf("CH_READ_SITE_LIST on: visitors_today = %d, want 2 (the shared pageview + the ClickHouse-only marker)", got)
	}
	if after := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(CHSiteListSurface, "clickhouse", "ok")); after <= before {
		t.Fatal("pulse_analytics_read_total{surface=site_list,engine=clickhouse,result=ok} did not rise")
	}
}

// TestSiteListCarriesTheSevenDaysBefore (24-11-2026): under CH_READ_SITE_LIST the ClickHouse arm reads 14 site-local
// days, so a ClickHouse-only visitor ten days ago counts in visitors_prev_7d and stays out of the 7 days, and one twenty
// days ago counts in neither. Mutation check: the arm's Start back at overviewDays-1 leaves visitors_prev_7d at 0.
func TestSiteListCarriesTheSevenDaysBefore(t *testing.T) {
	statsE2EResetRouter(t)
	db, orgID, siteID, cc, _ := statsE2ESetup(t, 0)
	chAddr, writerUser, writerPass, _, _ := e2eCHEnv(t)
	ch := e2eCHRawConn(t, chAddr, writerUser, writerPass)
	ctx := context.Background()
	now := time.Now().UTC()
	e2eInsertCHOnlyEventAt(t, ctx, ch, siteID, "pulse-overview-d10-"+siteID, "/pulse-overview-ten-days-ago", now.AddDate(0, 0, -10))
	e2eInsertCHOnlyEventAt(t, ctx, ch, siteID, "pulse-overview-d20-"+siteID, "/pulse-overview-twenty-days-ago", now.AddDate(0, 0, -20))

	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "clickhouse", Client: cc, CHTimeout: 5 * time.Second, WatermarkBudget: time.Second})
	router := chread.NewClient(chread.Config{Client: cc, Surfaces: map[string]config.CHReadMode{CHSiteListSurface: config.CHReadOn}})
	database.SetCHReadModeResolver(router)
	SetCHReadRouterClient(router)

	code, sites, _ := getOverview(t, overviewRouter(db, orgID, ""))
	if code != http.StatusOK {
		t.Fatalf("GET /sites/overview: status %d", code)
	}
	for _, s := range sites {
		if s.SiteID != siteID {
			continue
		}
		if s.VisitorsPrev7d != 1 {
			t.Fatalf("visitors_prev_7d = %d, want 1 (the visitor ten days ago; the one twenty days ago is outside the 14 days)", s.VisitorsPrev7d)
		}
		sum := 0
		for _, d := range s.Daily {
			sum += d.Visitors
		}
		if s.Visitors7d != sum {
			t.Fatalf("visitors_7d = %d, want the sum of its 7 days, %d", s.Visitors7d, sum)
		}
		return
	}
	t.Fatalf("site %s missing from the overview", siteID)
}
