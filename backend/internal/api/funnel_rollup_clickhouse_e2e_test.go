package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/analytics/chwriter"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// PUL-17 Phase 2 — the saved-funnel readers' stored days on ClickHouse (pulse.funnel_daily, their
// only store), end to end through the three HTTP handlers that reach them (single-funnel stats, the
// funnel list, the trends). The equivalence of the reads is internal/database's
// (TestFunnelRollupCHEquivalenceAcrossDSTWindowsAndVersions); these prove the WIRING: a confirmed
// closed day held only by ClickHouse is answered from it with CH_READ_FUNNEL_ROLLUP on, and with it
// off — also when CH_READ_FUNNELS (the live scans) is on, the audit's finding — every handler fails
// (there is no Postgres funnel_daily) instead of answering; and the reset handler clears
// pulse.funnel_daily.

// funnelDailyE2EWriter opens the ClickHouse writer as the production-shaped writer identity when CI
// provides it (CLICKHOUSE_TEST_FUNNEL_DAILY_WRITER_*), else as the fixture writer.
func funnelDailyE2EWriter(t *testing.T) *chwriter.Client {
	t.Helper()
	chAddr, writerUser, writerPass, _, _ := e2eCHEnv(t)
	if u := os.Getenv("CLICKHOUSE_TEST_FUNNEL_DAILY_WRITER_USERNAME"); u != "" {
		writerUser, writerPass = u, os.Getenv("CLICKHOUSE_TEST_FUNNEL_DAILY_WRITER_PASSWORD")
	}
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

// TestFunnelRollupRoutesThroughClickHouse: pulse.funnel_daily holds 777 entrants for a confirmed
// closed day that has no raw event at all. Off (alone, and with CH_READ_FUNNELS on) every handler
// answers 500 and counts a failed Postgres read — never 0, which would read as a funnel nobody
// entered; on, every handler answers 777 from ClickHouse.
//
// MUTATION CHECKS: drop funnelDailyRowsRouted's own surface tag → with CH_READ_FUNNELS on and
// CH_READ_FUNNEL_ROLLUP off the read follows the handler's live-scan tag and is not counted under
// funnel_rollup; with only funnel_rollup on it never reaches ClickHouse (no 777). Make the Postgres
// leaf answer an empty slice → off answers 200 with 0.
func TestFunnelRollupRoutesThroughClickHouse(t *testing.T) {
	statsE2EResetRouter(t)
	db, orgID, siteID, cc, _ := statsE2ESetup(t, 0)
	w := funnelDailyE2EWriter(t)
	ctx := context.Background()
	t.Cleanup(func() { _, _ = w.DeleteFunnelDailySite(context.Background(), siteID) })

	funnel, err := db.CreateFunnel(dbtesting.FixtureCtx(ctx), siteID, "rollup-routing-e2e", "", []database.FunnelStep{
		{Order: 0, Value: "/fr-a", Type: "exact"},
		{Order: 1, Value: "/fr-b", Type: "exact"},
	})
	if err != nil {
		t.Fatal(err)
	}
	day := pageDailyE2EToday(t, db, siteID).AddDate(0, 0, -3)
	date := day.Format("2006-01-02")
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM rollup_state WHERE site_id = $1`, siteID)
	})
	if _, err := db.DB().Exec(`INSERT INTO rollup_state (site_id, date, kind, computed_at) VALUES ($1, $2::date, 'funnels', NOW())`, siteID, date); err != nil {
		t.Fatal(err)
	}
	if err := w.FunnelDailyInsertRows(ctx, siteID, day, []chwriter.FunnelDailyInsert{
		{FunnelDailyCHStep: database.FunnelDailyCHStep{FunnelID: funnel.ID, StepNo: 1, Reached: 777}, Version: 1},
		{FunnelDailyCHStep: database.FunnelDailyCHStep{FunnelID: funnel.ID, StepNo: 2, Reached: 7}, Version: 1},
	}); err != nil {
		t.Fatal(err)
	}
	database.SetFunnelRollupCHArm(cc.FunnelRollupCHArm(5 * time.Second))
	database.SetFunnelCHArms(cc.FunnelCHArms(5*time.Second, time.Second))
	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "clickhouse", Client: cc, CHTimeout: 5 * time.Second, WatermarkBudget: time.Second})
	t.Cleanup(func() { database.SetFunnelRollupCHArm(nil); database.SetFunnelCHArms(nil) })

	q := "?start_date=" + date + "&end_date=" + date
	serve := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		r := gin.New()
		r.Use(setOrg(orgID))
		r.GET("/sites/:id/funnels/stats", GetAllFunnelStatsHandler(db))
		r.GET("/sites/:id/funnels/:funnelID/stats", GetFunnelStatsHandler(db))
		r.GET("/sites/:id/funnels/:funnelID/trends", GetFunnelTrendsHandler(db))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}
	paths := []string{
		"/sites/" + siteID + "/funnels/" + funnel.ID + "/stats" + q,
		"/sites/" + siteID + "/funnels/stats" + q,
		"/sites/" + siteID + "/funnels/" + funnel.ID + "/trends" + q + "&interval=day",
	}
	get := func(path string, out any) {
		t.Helper()
		rec := serve(path)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			t.Fatal(err)
		}
	}
	entered := func() [3]int {
		t.Helper()
		var one database.FunnelStats
		get(paths[0], &one)
		var all struct {
			Stats map[string]*database.FunnelStats `json:"stats"`
		}
		get(paths[1], &all)
		var tr database.FunnelTrends
		get(paths[2], &tr)
		if len(one.Steps) != 2 || all.Stats[funnel.ID] == nil || len(tr.Entered) != 1 {
			t.Fatalf("unexpected shapes: stats %+v, list %+v, trends %+v", one, all.Stats, tr)
		}
		return [3]int{one.Steps[0].Visitors, all.Stats[funnel.ID].Steps[0].Visitors, tr.Entered[0]}
	}
	install := func(surfaces map[string]config.CHReadMode) {
		router := chread.NewClient(chread.Config{Client: cc, Surfaces: surfaces})
		database.SetCHReadModeResolver(router)
		SetCHReadRouterClient(router)
	}
	reads := func(engine string) float64 {
		return testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHFunnelRollupSurface, engine, "ok"))
	}
	pgErrors := func() float64 {
		return testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHFunnelRollupSurface, "postgres", "error"))
	}

	for _, surfaces := range []map[string]config.CHReadMode{
		{},
		{database.CHFunnelsSurface: config.CHReadOn},
	} {
		install(surfaces)
		before, okBefore := pgErrors(), reads("postgres")
		for _, path := range paths {
			if rec := serve(path); rec.Code != http.StatusInternalServerError {
				t.Fatalf("CH_READ_FUNNEL_ROLLUP off (surfaces %v): GET %s answered %d %s, want 500 (there is no Postgres funnel_daily)", surfaces, path, rec.Code, rec.Body.String())
			}
		}
		if d := pgErrors() - before; d != 3 {
			t.Fatalf("CH_READ_FUNNEL_ROLLUP off (surfaces %v): %v failed Postgres funnel_rollup reads counted, want 3", surfaces, d)
		}
		if reads("postgres") != okBefore {
			t.Fatalf("CH_READ_FUNNEL_ROLLUP off (surfaces %v): a Postgres funnel_rollup read succeeded", surfaces)
		}
	}

	install(map[string]config.CHReadMode{database.CHFunnelRollupSurface: config.CHReadOn})
	before, pgBefore := reads("clickhouse"), reads("postgres")
	if got := entered(); got != [3]int{777, 777, 777} {
		t.Fatalf("CH_READ_FUNNEL_ROLLUP on: entered %v, want pulse.funnel_daily's 777 from every handler", got)
	}
	if d := reads("clickhouse") - before; d != 3 {
		t.Fatalf("CH_READ_FUNNEL_ROLLUP on: %v ClickHouse reads, want 3", d)
	}
	if reads("postgres") != pgBefore {
		t.Fatal("CH_READ_FUNNEL_ROLLUP on: the Postgres leaf was still reached")
	}
}

// TestResetSiteDataClearsClickHouseFunnelDaily: POST /sites/:id/reset with the analytics module
// leaves no pulse.funnel_daily row of the site on disk.
//
// MUTATION CHECK: delete the handler's ResetFunnelDailyCH call → the rows survive and this fails.
func TestResetSiteDataClearsClickHouseFunnelDaily(t *testing.T) {
	statsE2EResetRouter(t)
	db, orgID, siteID, _, _ := statsE2ESetup(t, 0)
	w := funnelDailyE2EWriter(t)
	database.SetFunnelDailyCHWriter(w)
	t.Cleanup(func() { database.SetFunnelDailyCHWriter(nil) })
	t.Cleanup(func() { _, _ = w.DeleteFunnelDailySite(context.Background(), siteID) })
	funnel, err := db.CreateFunnel(dbtesting.FixtureCtx(context.Background()), siteID, "reset-e2e", "", []database.FunnelStep{{Value: "/r", Type: "exact"}})
	if err != nil {
		t.Fatal(err)
	}
	day := pageDailyE2EToday(t, db, siteID).AddDate(0, 0, -1)
	if err := w.FunnelDailyInsertRows(context.Background(), siteID, day, []chwriter.FunnelDailyInsert{
		{FunnelDailyCHStep: database.FunnelDailyCHStep{FunnelID: funnel.ID, StepNo: 1, Reached: 3}, Version: 1},
	}); err != nil {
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
	refs, err := w.FunnelDailyFunnels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(refs, func(r database.FunnelDailyCHRef) bool { return r.SiteID == siteID }) {
		t.Fatal("pulse.funnel_daily still holds physical rows for the site after an analytics reset")
	}
}
