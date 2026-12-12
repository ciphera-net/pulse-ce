package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ─── Cut gate 8: the dashboard's Postgres per-card path after the ingest cut ──────────────────────
//
// Before the cut the per-card fan-out is the only implementation of the dashboard shapes ClickHouse
// cannot answer yet, so it serves them, counted. After the cut (database.PostgresEventsRetired) it
// would serve a table frozen at the cut with a 200, so it is refused for every reason it is reached:
// 422, counted on pulse_dashboard_engine_fallback_total{reason="refused_<reason>"}, Postgres' data
// nowhere in the body.

// setIngestCut turns the cut's read rule on or off for one test.
func setIngestCut(t *testing.T, on bool) {
	t.Helper()
	prev := database.PostgresEventsRetired()
	database.SetPostgresEventsRetired(on)
	t.Cleanup(func() { database.SetPostgresEventsRetired(prev) })
}

func fallbackCount(reason string) float64 {
	return testutil.ToFloat64(metrics.DashboardEngineFallbackTotal.WithLabelValues(reason))
}

// TestDashboardPerCardPathIsRefusedAfterTheCut: a 7-day unfiltered range with per-day state off is
// an ineligible shape for the raw ClickHouse engine (over DASHBOARD_CH_MAX_RANGE). Before the cut the
// per-card path answers it from Postgres (200, the Postgres-only path in the body); after the cut the
// same request is 422, counted as refused_ineligible_shape, and Postgres' row is not in the body. The
// warmer's background build of the same shape is refused the same way.
//
// MUTATION CHECK: removing the `if database.PostgresEventsRetired()` refusal before the per-card
// fan-out in buildDashboardOnce answers the cut request 200 from Postgres and fails this test.
func TestDashboardPerCardPathIsRefusedAfterTheCut(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping integration test")
	}
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)
	const marker = "/gate8-postgres-only-row"
	if _, err := db.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp)
		VALUES (gen_random_uuid(), $1, $2, 'pageview', $3, 'desktop', now() - interval '2 days')`,
		site.ID, "gate8-session-"+site.ID, marker); err != nil {
		t.Fatalf("seed pageview: %v", err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })

	// Configured, never reached: an over-range unfiltered shape is decided before any dial.
	cc := chdash.Open(chdash.Config{
		PreCutWatermark: precut.Watermark,
		Addr:            []string{"127.0.0.1:1"}, Database: "pulse",
		MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: time.Minute, DialTimeout: 200 * time.Millisecond,
	})
	t.Cleanup(func() { _ = cc.Close() })
	prev := dashboardEngineConfig()
	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "clickhouse", Client: cc, CHTimeout: 5 * time.Second, WatermarkBudget: time.Second})
	t.Cleanup(func() { SetDashboardEngineConfig(prev) })

	get := func() *httptest.ResponseRecorder {
		dashboardCache, _, _ := newWarmerDeps(t) // a fresh Redis per request: never a cached answer
		r := gin.New()
		r.Use(setOrg(orgID))
		r.GET("/sites/:id/dashboard", ReadReplicaMiddleware(db), GetDashboardHandler(db, dashboardCache))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+site.ID+"/dashboard?period=7d&interval=day&limit=10", nil))
		return w
	}

	// Before the cut: unchanged — the per-card path answers from Postgres, counted ineligible_shape.
	setIngestCut(t, false)
	shape := fallbackCount("ineligible_shape")
	w := get()
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), marker) {
		t.Fatalf("before the cut: %d %q; want 200 from the per-card Postgres path", w.Code, w.Body.String())
	}
	if d := fallbackCount("ineligible_shape") - shape; d != 1 {
		t.Fatalf("before the cut: ineligible_shape +%v, want +1", d)
	}

	// After the cut: refused.
	setIngestCut(t, true)
	shape = fallbackCount("ineligible_shape")
	refused := fallbackCount(database.RefusedReason("ineligible_shape"))
	perCard := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardPerCardRead))
	w = get()
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("after the cut: %d %q; want 422 (no Postgres answer)", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), marker) {
		t.Fatal("after the cut the response carries Postgres' row: the per-card path answered")
	}
	if d := fallbackCount(database.RefusedReason("ineligible_shape")) - refused; d != 1 {
		t.Errorf("after the cut: refused_ineligible_shape +%v, want +1", d)
	}
	if d := fallbackCount("ineligible_shape") - shape; d != 0 {
		t.Errorf("after the cut: ineligible_shape +%v, want 0 (nothing was served by Postgres)", d)
	}
	if d := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardPerCardRead)) - perCard; d != 0 {
		t.Errorf("after the cut: dashboard_per_card +%v, want 0", d)
	}

	// The warmer's build of the same shape: refused too, never a Postgres fan-out in the background.
	dashboardCache, _, _ := newWarmerDeps(t)
	start := time.Now().AddDate(0, 0, -7)
	in := dashboardBuildInput{site: site, siteID: site.ID, startDate: start, endDate: time.Now(), interval: "day", limit: 10, background: true}
	refused = fallbackCount(database.RefusedReason("ineligible_shape"))
	warmer := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardWarmerPerCardRead))
	resp, _, err := buildDashboardOnce(context.Background(), db, dashboardCache, in)
	var refusal *database.PostgresReadRefusedError
	if resp != nil || !errors.As(err, &refusal) || refusal.Surface != dashboardWarmerPerCardRead || refusal.Reason != "ineligible_shape" {
		t.Fatalf("the warmer after the cut: resp=%v err=%v; want a refusal of dashboard_warmer_per_card", resp != nil, err)
	}
	if d := fallbackCount(database.RefusedReason("ineligible_shape")) - refused; d != 1 {
		t.Errorf("the warmer after the cut: refused_ineligible_shape +%v, want +1", d)
	}
	if d := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardWarmerPerCardRead)) - warmer; d != 0 {
		t.Errorf("the warmer after the cut: dashboard_warmer_per_card +%v, want 0", d)
	}
}

// TestDashboardEveryPerCardReasonIsRefusedAfterTheCut covers the reasons that need ClickHouse to
// decide: a range per-day state cannot answer (daystate_ineligible), a filtered range over the raw
// build's budget (filtered_over_budget), and a filter on a range past the cap (ineligible_shape). Each
// is answered by the per-card path before the cut and refused after it, while a range ClickHouse does
// answer is still served, after the cut, by ClickHouse alone. A ClickHouse failure stays the
// classified ClickHouse error it was (never a refusal, never Postgres).
//
// MUTATION CHECKS: the per-card refusal removed (each cut request answers 200 from Postgres); the
// daystate_ineligible or filtered_over_budget label not recorded on perCardReason (the refusal is
// counted as ineligible_shape and the reason's assertion fails).
func TestDashboardEveryPerCardReasonIsRefusedAfterTheCut(t *testing.T) {
	wmResetEngines(t)
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)

	// 1. daystate_ineligible and a filter past the cap, on the all-time site.
	orgID, site, ch, cc, first := wmAllTimeSite(t, db)
	wmEngines(t, cc, "shared")
	cutInstallRouter(t, cc)
	now := time.Now().In(wmLoc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, wmLoc)
	wmBuildState(t, ch, site.ID, first.AddDate(0, 0, 1), today) // the first day has no state

	for _, tc := range []struct {
		name, query, reason string
	}{
		{"a range per-day state cannot answer", "period=all&interval=day&limit=10", "daystate_ineligible"},
		{"a filter on a range past the cap", "period=all&interval=day&limit=10&filters=v2:country|is|BE", "ineligible_shape"},
	} {
		setIngestCut(t, false)
		if code, _, body := wmGetDashboard(t, db, orgID, site.ID, tc.query); code != http.StatusOK {
			t.Fatalf("%s before the cut: %d %s; want the per-card answer", tc.name, code, body)
		}
		setIngestCut(t, true)
		refused := fallbackCount(database.RefusedReason(tc.reason))
		perCard := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardPerCardRead))
		code, _, body := wmGetDashboard(t, db, orgID, site.ID, tc.query)
		if code != http.StatusUnprocessableEntity {
			t.Fatalf("%s after the cut: %d %s; want 422", tc.name, code, body)
		}
		if d := fallbackCount(database.RefusedReason(tc.reason)) - refused; d != 1 {
			t.Errorf("%s after the cut: refused_%s +%v, want +1", tc.name, tc.reason, d)
		}
		if d := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(dashboardPerCardRead)) - perCard; d != 0 {
			t.Errorf("%s after the cut: dashboard_per_card +%v: the per-card path ran", tc.name, d)
		}
	}

	// Every day built: ClickHouse answers the same request after the cut, and only ClickHouse.
	wmBuildState(t, ch, site.ID, first, first)
	setIngestCut(t, true)
	code, resp, body := wmGetDashboard(t, db, orgID, site.ID, "period=all&interval=day&limit=10")
	if code != http.StatusOK || !containsPath(resp.TopPages, wmMarker) {
		t.Fatalf("a range ClickHouse answers, after the cut: %d (marker %v) %s; want 200 from ClickHouse", code, containsPath(resp.TopPages, wmMarker), body)
	}

	// 2. filtered_over_budget: the scan guard refuses a filtered range over the cap.
	setIngestCut(t, false)
	_, flSite, _, flCC := flSeed(t, db)
	dashboardCache, _, _ := newWarmerDeps(t)
	in := dashboardBuildInput{site: flSite, siteID: flSite.ID, startDate: wmDay(2024, 11, 6), endDate: wmEndOfDay(2025, 11, 5),
		interval: "day", limit: 10, filters: []database.DimensionFilter{flF("country", "is", "BE", "FR")}}
	flEngines(t, flCC, "shared", 5)
	if _, _, err := buildDashboardOnce(context.Background(), db, dashboardCache, in); err != nil {
		t.Fatalf("filtered over budget before the cut: %v; want the per-card answer", err)
	}
	setIngestCut(t, true)
	refused := fallbackCount(database.RefusedReason("filtered_over_budget"))
	overBudget := fallbackCount("filtered_over_budget")
	got, _, err := buildDashboardOnce(context.Background(), db, dashboardCache, in)
	var refusal *database.PostgresReadRefusedError
	if got != nil || !errors.As(err, &refusal) || refusal.Reason != "filtered_over_budget" {
		t.Fatalf("filtered over budget after the cut: resp=%v err=%v; want a filtered_over_budget refusal", got != nil, err)
	}
	if d := fallbackCount(database.RefusedReason("filtered_over_budget")) - refused; d != 1 {
		t.Errorf("filtered over budget after the cut: refused_filtered_over_budget +%v, want +1", d)
	}
	if d := fallbackCount("filtered_over_budget") - overBudget; d != 0 {
		t.Errorf("filtered over budget after the cut: filtered_over_budget +%v, want 0", d)
	}

	// 3. A ClickHouse failure after the cut stays the ClickHouse error (no refusal, no Postgres).
	chAddr, _, _, dashUser, dashPass := e2eCHEnv(t)
	broken := chdash.Open(chdash.Config{PreCutWatermark: precut.Watermark, Addr: []string{chAddr}, Database: "pulse", Username: dashUser, Password: dashPass,
		MaxOpenConns: 2, MaxIdleConns: 2, ConnMaxLifetime: time.Minute, DialTimeout: 2 * time.Second, MaxQueryMemoryBytes: 1})
	t.Cleanup(func() { _ = broken.Close() })
	broken.StartAvailabilityProbe(25*time.Millisecond, 2*time.Second)
	for deadline := time.Now().Add(5 * time.Second); !broken.Available() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "clickhouse", Client: broken, CHTimeout: 5 * time.Second, WatermarkBudget: time.Second})
	SetDaystateEngineConfig(DaystateEngineConfig{})
	todayIn := dashboardBuildInput{site: site, siteID: site.ID, startDate: today, endDate: today.Add(24*time.Hour - time.Microsecond), interval: "hour", limit: 10}
	got, _, err = buildDashboardOnce(context.Background(), db, dashboardCache, todayIn)
	if got != nil || err == nil || errors.Is(err, database.ErrPostgresEventsRetired) {
		t.Fatalf("a ClickHouse failure after the cut: resp=%v err=%v; want the ClickHouse error", got != nil, err)
	}
}

// cutInstallRouter installs the read router the way the cut boots it: every surface the dashboard
// route reads is on (cmd/server refuses the cut with any known surface not on), so the only Postgres
// path left to refuse is the one under test.
func cutInstallRouter(t *testing.T, cc *chdash.Client) {
	t.Helper()
	wmInstallRouter(t, cc)
	// The Journeys data-window floor (no flows on these sites): its own surface is on too.
	database.SetJourneyFirstDayCHArm(func(context.Context, string) (string, bool, error) { return "", false, nil })
	t.Cleanup(func() { database.SetJourneyFirstDayCHArm(nil) })
	rc := chread.NewClient(chread.Config{
		Client: cc,
		Surfaces: map[string]config.CHReadMode{
			database.CHRealtimeSurface:     config.CHReadOn,
			database.CHDataWindowSurface:   config.CHReadOn,
			database.CHJourneysReadSurface: config.CHReadOn,
		},
	})
	database.SetCHReadModeResolver(rc)
	SetCHReadRouterClient(rc)
}

// TestRespondAnalyticsReadErrorRefusalIs422: a refusal is not temporary (a retry gets the same
// answer), so it is 422 without Retry-After, never the generic 500.
func TestRespondAnalyticsReadErrorRefusalIs422(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	respondAnalyticsReadError(c, &database.PostgresReadRefusedError{Surface: "stats", Reason: "ineligible"}, "generic")
	if w.Code != http.StatusUnprocessableEntity || w.Header().Get("Retry-After") != "" {
		t.Fatalf("refusal answered %d (Retry-After %q); want 422 without Retry-After", w.Code, w.Header().Get("Retry-After"))
	}
}

// TestTodaySinglePassNeverRunsAfterTheCut: the Postgres Today single pass runs BEFORE either
// ClickHouse engine, so with TODAY_SINGLE_PASS=on it would answer Today from Postgres `events`
// whatever DASHBOARD_ENGINE says. cmd/server refuses that combination at boot; buildDashboardOnce
// also never runs it after the cut. Here the ClickHouse engine is configured and unreachable, so
// before the cut the single pass answers 200 from Postgres and after it the request reaches
// ClickHouse and fails 503 (no Postgres answer).
//
// MUTATION CHECK: dropping `!database.PostgresEventsRetired()` from tspEligible answers the cut
// request 200 from Postgres.
func TestTodaySinglePassNeverRunsAfterTheCut(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping integration test")
	}
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)
	const marker = "/gate8-single-pass-row"
	if _, err := db.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp)
		VALUES (gen_random_uuid(), $1, $2, 'pageview', $3, 'desktop', now())`,
		site.ID, "gate8-tsp-"+site.ID, marker); err != nil {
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
	database.SetTodaySinglePassConfig(database.TodaySinglePassConfig{Mode: "on", WorkMem: "16MB", Timeout: 25 * time.Second, Concurrency: 2, Statements: 1})
	t.Cleanup(func() {
		database.SetTodaySinglePassConfig(database.TodaySinglePassConfig{Mode: "off", WorkMem: "16MB", Timeout: 25 * time.Second, Concurrency: 2, Statements: 1, ShadowSample: 0.1})
	})

	get := func() *httptest.ResponseRecorder {
		dashboardCache, _, _ := newWarmerDeps(t)
		r := gin.New()
		r.Use(setOrg(orgID))
		r.GET("/sites/:id/dashboard", ReadReplicaMiddleware(db), GetDashboardHandler(db, dashboardCache))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+site.ID+"/dashboard?period=today&interval=hour&limit=10", nil))
		return w
	}
	setIngestCut(t, false)
	waits := histogramCount(t, metrics.DashboardTodaySinglePassWaitSeconds)
	if w := get(); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), marker) {
		t.Fatalf("before the cut: %d %q; want 200 from the Postgres single pass", w.Code, w.Body.String())
	}
	if histogramCount(t, metrics.DashboardTodaySinglePassWaitSeconds) == waits {
		t.Fatal("before the cut the single pass's wait histogram did not move: it cannot tell an attempt here")
	}
	setIngestCut(t, true)
	waits = histogramCount(t, metrics.DashboardTodaySinglePassWaitSeconds)
	w := get()
	if w.Code == http.StatusOK || strings.Contains(w.Body.String(), marker) {
		t.Fatalf("after the cut: %d %q; the single pass answered from Postgres", w.Code, w.Body.String())
	}
	if got := histogramCount(t, metrics.DashboardTodaySinglePassWaitSeconds); got != waits {
		t.Fatalf("after the cut the single pass was attempted (%v -> %v attempts): it reads Postgres `events`", waits, got)
	}
}

// histogramCount reads a histogram's sample count.
func histogramCount(t *testing.T, h prometheus.Histogram) uint64 {
	t.Helper()
	var m dto.Metric
	if err := h.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetHistogram().GetSampleCount()
}
