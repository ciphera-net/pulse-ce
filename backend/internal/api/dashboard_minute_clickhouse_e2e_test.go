package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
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
// PUL-16 Phase 2 — the minute grain on ClickHouse, end to end, and the Postgres-only reads counted.
// ══════════════════════════════════════════════════════════════════════════════════════════════
//
// The live ?minutes=N view (35.9 % of dashboard requests over 24 h to 09-10-2026) and the first
// three hours of a site-local Today ask for minute buckets. Before the statement's minute arm both
// ran the Postgres per-card fan-out. The leaf is proven equal to GetTimeSeriesStats' minute branch
// in internal/database (TestCHDashboardMinuteSeries*); these prove the WIRING: a real HTTP request
// reaches ClickHouse (a ClickHouse-only marker event is in the answer), and with ClickHouse down it
// fails (503), never serving Postgres.

// minuteE2EInsertCHOnlyEvent is e2eInsertCHOnlyEvent at an explicit instant: a live window ends at
// now floored to 5 s (liveWindowBounds), so a marker stamped "now" can fall just past it.
func minuteE2EInsertCHOnlyEvent(t *testing.T, ctx context.Context, ch *sql.DB, siteID, sessionID, path string, ts time.Time) {
	t.Helper()
	insertSQL := `INSERT INTO pulse.events (` + e2eChEventCols + `, _version, _deleted) VALUES (
		?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	if _, err := ch.ExecContext(ctx, insertSQL,
		uuid.New().String(), siteID, sessionID, sessionID, "pageview",
		path, nil,
		nil, nil, nil, "desktop", nil,
		nil, nil, nil, nil,
		nil, nil, nil, nil, nil,
		ts.UTC(), nil, nil, nil, nil,
		false, nil, uint64(1), uint8(0),
	); err != nil {
		t.Fatalf("minuteE2EInsertCHOnlyEvent: %v", err)
	}
}

// minuteE2ETodayInstant is a fixture instant `back` before now that a read of TODAY must contain
// (the seeded site's timezone is UTC). Right after 00:00 UTC, now-back is yesterday and those reads
// miss it: both tests below failed on a run at 00:01:47 UTC. todayInstant keeps it inside the current
// UTC day; in the day's first minute this waits until 00:01, so the kept instant is also safely in the
// past (a live window ends at now floored to 5 s).
func minuteE2ETodayInstant(back time.Duration) time.Time {
	now := time.Now().UTC()
	if wait := now.Truncate(24 * time.Hour).Add(time.Minute).Sub(now); wait > 0 {
		time.Sleep(wait)
		now = time.Now().UTC()
	}
	return todayInstant(now, back)
}

// todayInstant is now-back, or 30 s after the start of now's UTC day when now-back falls before it.
// now must be at least a minute into its UTC day (minuteE2ETodayInstant waits for that).
func todayInstant(now time.Time, back time.Duration) time.Time {
	now = now.UTC()
	midnight := now.Truncate(24 * time.Hour)
	if at := now.Add(-back); !at.Before(midnight) {
		return at
	}
	return midnight.Add(30 * time.Second)
}

// minuteE2EInstallRouter turns the dashboard engine and the series and lists surfaces on against
// cc (statsE2EResetRouter undoes it).
func minuteE2EInstallRouter(t *testing.T, cc *chdash.Client) {
	t.Helper()
	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "clickhouse", Client: cc, CHTimeout: 5 * time.Second, WatermarkBudget: time.Second})
	rc := chread.NewClient(chread.Config{
		Client: cc,
		Surfaces: map[string]config.CHReadMode{
			CHSeriesSurface:            config.CHReadOn,
			CHListsSurface:             config.CHReadOn,
			database.CHRealtimeSurface: config.CHReadOn,
		},
	})
	database.SetCHReadModeResolver(rc)
	SetCHReadRouterClient(rc)
}

// TestLiveDashboardIsServedByClickHouse: GET /dashboard?minutes=30 is answered by the ClickHouse
// engine (the ClickHouse-only marker is the top page and is counted in a minute bucket) and never
// reaches the per-card Postgres path.
//
// MUTATION CHECKS: removing "minute" from chDashboardEligible's interval gate sends the request to
// the per-card path — the marker is absent and both ineligible counters move; marking the realtime
// read ineligible (chRealtimeSurfaceCtx) counts 1 visitor from Postgres instead of 2.
func TestLiveDashboardIsServedByClickHouse(t *testing.T) {
	statsE2EResetRouter(t)
	db, orgID, siteID, cc, _ := statsE2ESetup(t, 0)
	chAddr, writerUser, writerPass, _, _ := e2eCHEnv(t)
	ch := e2eCHRawConn(t, chAddr, writerUser, writerPass)
	const marker = "/pul16-live-minute-chonly"
	minuteE2EInsertCHOnlyEvent(t, context.Background(), ch, siteID, "pul16-live-"+siteID, marker, time.Now().Add(-2*time.Minute))
	minuteE2EInstallRouter(t, cc)
	dashboardCache, _, _ := newWarmerDeps(t)

	perCardBefore := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardPerCardRead))
	shapeBefore := testutil.ToFloat64(metrics.DashboardEngineFallbackTotal.WithLabelValues("ineligible_shape"))

	r := gin.New()
	r.Use(setOrg(orgID))
	r.GET("/sites/:id/dashboard", ReadReplicaMiddleware(db), GetDashboardHandler(db, dashboardCache))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+siteID+"/dashboard?minutes=30&limit=10", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /dashboard?minutes=30 returned %d %s", w.Code, w.Body.String())
	}
	var resp DashboardResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.TopPages) == 0 || !containsPath(resp.TopPages, marker) {
		t.Fatalf("the ClickHouse-only marker is not in top_pages (%d rows) — the live view was not served by ClickHouse", len(resp.TopPages))
	}
	if len(resp.DailyStats) < 30 {
		t.Fatalf("daily_stats has %d buckets, want the 30-minute window's minutes", len(resp.DailyStats))
	}
	pv := 0
	for _, b := range resp.DailyStats {
		pv += b.Pageviews
	}
	if pv != resp.Stats.Pageviews || pv == 0 {
		t.Errorf("minute buckets sum to %d pageviews, headline says %d", pv, resp.Stats.Pageviews)
	}
	if got := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardPerCardRead)); got != perCardBefore {
		t.Errorf("pulse_analytics_read_ineligible_total{surface=dashboard_per_card} moved %v -> %v: the per-card Postgres path ran", perCardBefore, got)
	}
	// PUL-17: "visitors right now" is ClickHouse's too — the shared pageview and the
	// ClickHouse-only marker's session (Postgres alone would say 1).
	if resp.RealtimeVisitors != 2 {
		t.Errorf("realtime_visitors = %d, want 2 (counted on ClickHouse, marker included)", resp.RealtimeVisitors)
	}
	if got := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHRealtimeSurface, "clickhouse", "ok")); got < 1 {
		t.Error("the realtime surface's ClickHouse arm was never used")
	}
	if got := testutil.ToFloat64(metrics.DashboardEngineFallbackTotal.WithLabelValues("ineligible_shape")); got != shapeBefore {
		t.Errorf("ineligible_shape moved %v -> %v", shapeBefore, got)
	}
}

// TestLiveDashboardWithClickHouseDownAnswers503NeverPostgres is TestDashboardWithClickHouseDown-
// Answers503NeverPostgres for the live view: with the minute grain on ClickHouse, ClickHouse being
// down is an error, not a Postgres answer.
//
// MUTATION CHECK: removing "minute" from chDashboardEligible's interval gate answers 200 from
// Postgres and fails here.
func TestLiveDashboardWithClickHouseDownAnswers503NeverPostgres(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping integration test")
	}
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	dashboardCache, _, _ := newWarmerDeps(t)
	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)
	if _, err := db.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp)
		VALUES (gen_random_uuid(), $1, $2, 'pageview', '/pul16-live-postgres-has-data', 'desktop', now() - interval '2 minutes')`,
		site.ID, "pul16-live-session-"+site.ID); err != nil {
		t.Fatalf("seed pageview: %v", err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })

	cc := chdash.Open(chdash.Config{
		PreCutWatermark: precut.Watermark,
		Addr:            []string{"127.0.0.1:1"}, Database: "pulse",
		MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: time.Minute, DialTimeout: 200 * time.Millisecond,
	})
	t.Cleanup(func() { _ = cc.Close() })
	prev := dashboardEngineConfig()
	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "clickhouse", Client: cc, CHTimeout: 5 * time.Second, WatermarkBudget: time.Second})
	t.Cleanup(func() { SetDashboardEngineConfig(prev) })

	perCardBefore := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardPerCardRead))
	r := gin.New()
	r.Use(setOrg(orgID))
	r.GET("/sites/:id/dashboard", ReadReplicaMiddleware(db), GetDashboardHandler(db, dashboardCache))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+site.ID+"/dashboard?minutes=30&limit=10", nil))

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /dashboard?minutes=30 with ClickHouse down returned %d %q, want 503 (no Postgres)", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "pul16-live-postgres-has-data") {
		t.Error("the response carries the Postgres data")
	}
	if got := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardPerCardRead)); got != perCardBefore {
		t.Errorf("the per-card Postgres path ran (dashboard_per_card %v -> %v)", perCardBefore, got)
	}
}

// TestMinuteSeriesCardIsServedByClickHouse: GET /daily?interval=minute (the series card) reads the
// minute arm through the router — the ClickHouse-only marker is counted.
//
// MUTATION CHECK: removing "minute" from chread's chEligibleIntervals makes the read ineligible:
// Postgres answers without the marker and pulse_analytics_read_ineligible_total{surface=series}
// moves.
func TestMinuteSeriesCardIsServedByClickHouse(t *testing.T) {
	statsE2EResetRouter(t)
	db, orgID, siteID, cc, _ := statsE2ESetup(t, 0)
	chAddr, writerUser, writerPass, _, _ := e2eCHEnv(t)
	ch := e2eCHRawConn(t, chAddr, writerUser, writerPass)
	at := minuteE2ETodayInstant(3 * time.Minute)
	minuteE2EInsertCHOnlyEvent(t, context.Background(), ch, siteID, "pul16-series-"+siteID, "/pul16-series-minute-chonly", at)
	minuteE2EInstallRouter(t, cc)

	ineligibleBefore := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(CHSeriesSurface))
	okBefore := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(CHSeriesSurface, "clickhouse", "ok"))

	r := gin.New()
	r.Use(setOrg(orgID))
	r.GET("/sites/:id/daily", GetDailyStatsHandler(db))
	day := at.Format("2006-01-02")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+siteID+"/daily?interval=minute&start_date="+day+"&end_date="+day, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /daily?interval=minute returned %d %s", w.Code, w.Body.String())
	}
	if got := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(CHSeriesSurface, "clickhouse", "ok")); got <= okBefore {
		t.Fatal("the series surface's ClickHouse arm was never attempted")
	}
	if got := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(CHSeriesSurface)); got != ineligibleBefore {
		t.Errorf("pulse_analytics_read_ineligible_total{surface=series} moved %v -> %v", ineligibleBefore, got)
	}
	var body struct {
		DailyStats []*database.DailyStat `json:"stats"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	minute := at.Truncate(time.Minute)
	found := false
	for _, b := range body.DailyStats {
		if b.Date.Equal(minute) && b.Pageviews >= 1 {
			found = true
		}
	}
	if !found {
		t.Fatalf("no minute bucket at %s carries the ClickHouse-only marker (%d buckets)", minute.Format(time.RFC3339), len(body.DailyStats))
	}
}

// TestListReadOver250RowsIsServedByClickHouse (PUL-17): a list read over the shared build's
// 250-row floor reads ClickHouse (the ClickHouse-only marker is in the answer) — it used to go to
// Postgres, uncounted.
//
// MUTATION CHECK: restoring chListLimitEligible's 250 cap serves Postgres (no marker) and counts
// the read on pulse_analytics_read_ineligible_total{surface=lists}.
func TestListReadOver250RowsIsServedByClickHouse(t *testing.T) {
	statsE2EResetRouter(t)
	db, orgID, siteID, cc, _ := statsE2ESetup(t, 0)
	chAddr, writerUser, writerPass, _, _ := e2eCHEnv(t)
	ch := e2eCHRawConn(t, chAddr, writerUser, writerPass)
	const marker = "/pul17-list-300-chonly"
	minuteE2EInsertCHOnlyEvent(t, context.Background(), ch, siteID, "pul17-list-"+siteID, marker, minuteE2ETodayInstant(2*time.Minute))
	minuteE2EInstallRouter(t, cc)

	before := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(CHListsSurface))
	r := gin.New()
	r.Use(setOrg(orgID))
	r.GET("/sites/:id/pages", GetTopPagesHandler(db))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+siteID+"/pages?period=today&limit=300", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /pages?limit=300 returned %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), marker) {
		t.Fatalf("the ClickHouse-only marker is not in the 300-row list — it was served by Postgres: %s", w.Body.String())
	}
	if got := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(CHListsSurface)); got != before {
		t.Errorf("pulse_analytics_read_ineligible_total{surface=lists} moved %v -> %v", before, got)
	}
}

// TestIneligibleListReadIsCounted: a list read the ClickHouse engine cannot take (here: the engine
// configured off) is served by Postgres and, since PUL-16 Phase 2, counted on
// pulse_analytics_read_ineligible_total{surface=lists} instead of being invisible.
//
// MUTATION CHECK: returning the bare ctx from chListSurfaceCtx's ineligible branch (the pre-Phase-2
// code) leaves the counter flat and fails here.
func TestIneligibleListReadIsCounted(t *testing.T) {
	statsE2EResetRouter(t)
	db, orgID, siteID, cc, _ := statsE2ESetup(t, 0)
	minuteE2EInstallRouter(t, cc)
	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "postgres"})

	before := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(CHListsSurface))
	r := gin.New()
	r.Use(setOrg(orgID))
	r.GET("/sites/:id/pages", GetTopPagesHandler(db))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+siteID+"/pages?period=today&limit=10", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /pages returned %d %s", w.Code, w.Body.String())
	}
	if got := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(CHListsSurface)); got != before+1 {
		t.Errorf("pulse_analytics_read_ineligible_total{surface=lists} = %v, want %v", got, before+1)
	}
}

func containsPath(pages []*database.TopPage, path string) bool {
	for _, p := range pages {
		if p.Path == path {
			return true
		}
	}
	return false
}

// TestLiveCardLedBuildCarriesTheMinuteSeries: on a live poll a list card (interval "") can lead
// the shared build the dashboard's own ?minutes= request then joins. That build must carry the
// minute series (sharedBuildOrDirect marks every live build MinuteSeries), so the joining
// dashboard gets its chart from the SAME build — no second build, no empty chart.
//
// MUTATION CHECKS: dropping `if live { in.MinuteSeries = true }` from sharedBuildOrDirect splits
// the poll into two builds (the ch_marks count rises to 2); dropping it AND the key's
// WithMinuteSeries lets the dashboard join a build without minutes (an empty chart).
func TestLiveCardLedBuildCarriesTheMinuteSeries(t *testing.T) {
	chAddr, writerUser, writerPass, dashUser, dashPass := liveSharedBuildEnv(t)
	ctx := context.Background()
	db := dbtesting.OpenDB(t)
	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)
	siteID := site.ID
	ch := e2eCHRawConn(t, chAddr, writerUser, writerPass)

	end := time.Now().UTC().Add(-2 * time.Second)
	start := end.Add(-5 * time.Minute)
	for i, p := range []string{"/a", "/a", "/b", "/c", "/a", "/b", "/a", "/c"} {
		minuteE2EInsertCHOnlyEvent(t, ctx, ch, siteID, "pul16-card-led-"+siteID, p, start.Add(time.Duration(i+1)*30*time.Second))
	}
	if err := precut.StampAhead(ctx, ch, 0); err != nil {
		t.Fatalf("seed watermark: %v", err)
	}
	cc, err := chdash.NewClient(ctx, chdash.Config{
		PreCutWatermark: precut.Watermark,
		Addr:            []string{chAddr}, Database: "pulse", Username: dashUser, Password: dashPass,
		MaxOpenConns: 4, MaxIdleConns: 4, ConnMaxLifetime: time.Minute, DialTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("chdash.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	cc.StartAvailabilityProbe(25*time.Millisecond, 2*time.Second)
	for deadline := time.Now().Add(5 * time.Second); !cc.Available() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	cfg := DashboardEngineConfig{
		Mode: "clickhouse", Client: cc, CHTimeout: 20 * time.Second, WatermarkBudget: 2 * time.Second,
		SharedBuilds: chdash.NewSharedBuildStore(),
	}
	prevCfg := dashboardEngineConfig()
	SetDashboardEngineConfig(cfg)
	t.Cleanup(func() { SetDashboardEngineConfig(prevCfg) })
	testStart := time.Now().UTC()

	// Call 1: the card leads (interval "", live).
	arm := chListArm(chread.NewClient(chread.Config{Client: cc}), site, siteID, start, end, database.PageFilters{}, 100, true,
		func(d *database.TodayDashboard) []*database.TopPage { return d.TopPages })
	if pages, err := arm(ctx); err != nil || len(pages) == 0 {
		t.Fatalf("chListArm: %d pages, err %v", len(pages), err)
	}
	if n := liveSharedBuildChMarksCount(t, ch, testStart, dashUser); n != 1 {
		t.Fatalf("after the card's build: %d ch_marks statements, want 1", n)
	}

	// Call 2: the dashboard's own live build joins it.
	dashboardCache, _, _ := newWarmerDeps(t)
	in := buildTodaySinglePassInputForCH(site, siteID, start, end, "minute", 10, false)
	resp, _, _, err := buildDashboardViaClickHouse(ctx, cfg, db, dashboardCache, siteID, in,
		time.Now(), cfg.CHTimeout, cfg.WatermarkBudget, nil, make(chan struct{}, 10), nil, database.PageFilters{}, true, &DashboardResponse{}, sharedBuildRawOnly)
	if err != nil {
		t.Fatalf("buildDashboardViaClickHouse: %v", err)
	}
	if n := liveSharedBuildChMarksCount(t, ch, testStart, dashUser); n != 1 {
		t.Errorf("after the dashboard joined: %d ch_marks statements, want still 1 (one build per poll)", n)
	}
	pv := 0
	for _, b := range resp.DailyStats {
		pv += b.Pageviews
	}
	if len(resp.DailyStats) < 5 || pv != 8 {
		t.Fatalf("the joined dashboard's minute chart has %d buckets summing to %d pageviews, want the window's minutes summing to 8", len(resp.DailyStats), pv)
	}
}
