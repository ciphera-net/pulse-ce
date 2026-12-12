package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/analytics/chwriter"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// PUL-17 Phase 2 — page_daily's readers on ClickHouse, end to end through the HTTP handlers. The
// equivalence of the reads is internal/database's (TestPageTrendsCHEquivalenceAcrossDSTAndGaps,
// TestPageDecaySiteCHEquivalence); these prove the WIRING: the Pages handler's trend is tagged
// with its surface (a pulse.page_daily row reaches the response), and the reset handler clears
// pulse.page_daily.

// pageDailyE2EWriter opens the ClickHouse page_daily writer as the fixture writer.
func pageDailyE2EWriter(t *testing.T) *chwriter.Client {
	t.Helper()
	chAddr, writerUser, writerPass, _, _ := e2eCHEnv(t)
	w, err := chwriter.Open(chwriter.Config{Addr: []string{chAddr}, Database: "pulse", Username: writerUser, Password: writerPass, DialTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	if err := w.ApplySchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	return w
}

// pageDailyE2EToday is the site's own today, as the handler resolves period=today.
func pageDailyE2EToday(t *testing.T, db *database.Client, siteID string) time.Time {
	t.Helper()
	var tz string
	if err := db.DB().QueryRow(`SELECT COALESCE(timezone, '') FROM sites WHERE id = $1`, siteID).Scan(&tz); err != nil {
		t.Fatal(err)
	}
	loc := time.UTC
	if tz != "" {
		l, err := time.LoadLocation(tz)
		if err != nil {
			t.Fatal(err)
		}
		loc = l
	}
	n := time.Now().In(loc)
	return time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, loc)
}

// TestPagesTrendRoutesThroughClickHouse: with CH_READ_PAGE_TRENDS off the trend has no
// implementation (there is no Postgres page_daily): the read fails, is counted as a Postgres error,
// and the table still answers with an empty sparkline (the handler's own failure path); on, it is
// pulse.page_daily's 777 for the table's own path today.
//
// MUTATION CHECK: pass c.Request.Context() to AttachPageTrends instead of the tagged trendCtx →
// the "on" case still shows an empty trend and fails.
func TestPagesTrendRoutesThroughClickHouse(t *testing.T) {
	statsE2EResetRouter(t)
	db, orgID, siteID, cc, _ := statsE2ESetup(t, 0)
	w := pageDailyE2EWriter(t)
	t.Cleanup(func() { _, _ = w.DeleteSite(context.Background(), siteID) })
	const path = "/pulse282-stats-e2e" // statsE2ESetup's shared pageview
	today := pageDailyE2EToday(t, db, siteID)
	if err := w.Insert(context.Background(), siteID, today, []chwriter.PageDailyInsert{{Path: path, Pageviews: 777, Visitors: 1, Version: 1}}); err != nil {
		t.Fatal(err)
	}
	database.SetPageTrendsCHArm(cc.PageTrendsCHArm(5 * time.Second))
	t.Cleanup(func() { database.SetPageTrendsCHArm(nil) })

	get := func() *database.PageTableRow {
		t.Helper()
		r := gin.New()
		r.Use(setOrg(orgID))
		r.GET("/sites/:id/pages/table", GetPagesTableHandler(db))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sites/"+siteID+"/pages/table?period=today", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET pages/table: %d %s", rec.Code, rec.Body.String())
		}
		var resp struct {
			Pages []*database.PageTableRow `json:"pages"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		for _, p := range resp.Pages {
			if p.Path == path {
				return p
			}
		}
		t.Fatalf("the fixture's path is not in the table: %+v", resp.Pages)
		return nil
	}
	install := func(surfaces map[string]config.CHReadMode) {
		router := chread.NewClient(chread.Config{Client: cc, Surfaces: surfaces})
		database.SetCHReadModeResolver(router)
		SetCHReadRouterClient(router)
	}

	install(map[string]config.CHReadMode{})
	pgErrBefore := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHPageTrendsSurface, "postgres", "error"))
	if row := get(); len(row.Trend) != 0 {
		t.Fatalf("CH_READ_PAGE_TRENDS off: trend %v, want the empty one the handler serves when the trend fails", row.Trend)
	}
	if after := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHPageTrendsSurface, "postgres", "error")); after != pgErrBefore+1 {
		t.Fatalf("CH_READ_PAGE_TRENDS off: postgres error %v → %v, want +1 (no Postgres page_daily to read)", pgErrBefore, after)
	}

	install(map[string]config.CHReadMode{database.CHPageTrendsSurface: config.CHReadOn})
	before := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHPageTrendsSurface, "clickhouse", "ok"))
	if row := get(); len(row.Trend) != 1 || row.Trend[0] != 777 {
		t.Fatalf("CH_READ_PAGE_TRENDS on: trend %v, want [777] from pulse.page_daily", row.Trend)
	}
	if after := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHPageTrendsSurface, "clickhouse", "ok")); after != before+1 {
		t.Fatalf("clickhouse ok %v → %v", before, after)
	}
}

// TestResetSiteDataClearsClickHousePageDaily: POST /sites/:id/reset with the analytics module
// leaves no pulse.page_daily row of the site, live or on disk.
//
// MUTATION CHECK: delete the handler's ResetPageDailyCH call → the row survives and this fails.
func TestResetSiteDataClearsClickHousePageDaily(t *testing.T) {
	statsE2EResetRouter(t)
	db, orgID, siteID, _, _ := statsE2ESetup(t, 0)
	w := pageDailyE2EWriter(t)
	database.SetPageDailyCHWriter(w)
	t.Cleanup(func() { database.SetPageDailyCHWriter(nil) })
	today := pageDailyE2EToday(t, db, siteID)
	if err := w.Insert(context.Background(), siteID, today, []chwriter.PageDailyInsert{{Path: "/r", Pageviews: 3, Visitors: 2, Version: 1}}); err != nil {
		t.Fatal(err)
	}

	r := gin.New()
	r.Use(setOrg(orgID))
	r.POST("/sites/:id/reset", ResetSiteDataHandler(db))
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/sites/"+siteID+"/reset", bytes.NewBufferString(`{"modules":["analytics"]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST reset: %d %s", rec.Code, rec.Body.String())
	}
	live, err := w.LiveDay(context.Background(), siteID, today)
	if err != nil {
		t.Fatal(err)
	}
	if len(live) != 0 {
		t.Fatalf("pulse.page_daily still holds %+v after an analytics reset", live)
	}
	// Erased, not hidden: no row of the site is left on disk (a tombstone would keep the path).
	sites, err := w.Sites(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(sites, siteID) {
		t.Fatalf("pulse.page_daily still holds physical rows for the site after an analytics reset")
	}
}
