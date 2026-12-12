package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// TestDashboardWithClickHouseDownAnswers503NeverPostgres is PUL-16's end-to-end proof on the
// dashboard route (ruling 09-10-2026: no Postgres read fallback, one ClickHouse replica).
// ClickHouse is configured but unreachable while Postgres holds real data the old fallback would
// have served with a 200. The route must answer 503 with Retry-After, count the failure as
// `unavailable`, and never run the Postgres per-card path (counted as ineligible_shape when it
// runs for a shape ClickHouse cannot answer, which this request is not).
//
// MUTATION CHECK: restoring the pre-PUL-16 `if !cfg.Client.Available() { ...; return false }` in
// chDashboardEligible makes the request ineligible, the Postgres fan-out serves it, and this test
// fails on the 200.
func TestDashboardWithClickHouseDownAnswers503NeverPostgres(t *testing.T) {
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
		VALUES (gen_random_uuid(), $1, $2, 'pageview', '/pul16-postgres-has-data', 'desktop', now())`,
		site.ID, "pul16-session-"+site.ID); err != nil {
		t.Fatalf("seed pageview: %v", err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })

	// Port 1 on loopback refuses at once; the client is never probed, so Available() is false —
	// the state a real outage leaves it in.
	cc := chdash.Open(chdash.Config{
		PreCutWatermark: precut.Watermark,
		Addr:            []string{"127.0.0.1:1"}, Database: "pulse",
		MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: time.Minute, DialTimeout: 200 * time.Millisecond,
	})
	t.Cleanup(func() { _ = cc.Close() })
	prev := dashboardEngineConfig()
	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "clickhouse", Client: cc, CHTimeout: 5 * time.Second, WatermarkBudget: time.Second})
	t.Cleanup(func() { SetDashboardEngineConfig(prev) })

	unavailableBefore := testutil.ToFloat64(metrics.DashboardEngineErrorTotal.WithLabelValues(string(chdash.ErrorClassUnavailable)))
	ineligibleBefore := testutil.ToFloat64(metrics.DashboardEngineFallbackTotal.WithLabelValues("ineligible_shape"))

	r := gin.New()
	r.Use(setOrg(orgID))
	r.GET("/sites/:id/dashboard", ReadReplicaMiddleware(db), GetDashboardHandler(db, dashboardCache))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+site.ID+"/dashboard?period=today&interval=hour&limit=10", nil))

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /dashboard with ClickHouse down returned %d %q, want 503 (no Postgres fallback)", w.Code, w.Body.String())
	}
	if w.Header().Get("Retry-After") == "" {
		t.Error("503 without Retry-After")
	}
	if strings.Contains(w.Body.String(), "pul16-postgres-has-data") {
		t.Error("the response carries the Postgres data; it was served by Postgres")
	}
	if got := testutil.ToFloat64(metrics.DashboardEngineErrorTotal.WithLabelValues(string(chdash.ErrorClassUnavailable))); got != unavailableBefore+1 {
		t.Errorf("pulse_dashboard_engine_error_total{reason=unavailable} = %v, want %v", got, unavailableBefore+1)
	}
	if got := testutil.ToFloat64(metrics.DashboardEngineFallbackTotal.WithLabelValues("ineligible_shape")); got != ineligibleBefore {
		t.Errorf("pulse_dashboard_engine_fallback_total{reason=ineligible_shape} moved (%v -> %v); the Postgres per-card path ran", ineligibleBefore, got)
	}
}

// TestDashboardClickHouseQueryFailureIsAnErrorNeverPostgres pins the raw-engine branch: ClickHouse
// answers its availability probe but every query fails (a per-query memory cap of 1 byte, the same
// MEMORY_LIMIT_EXCEEDED a real oversized build gets). Before PUL-16 the request fell through to the
// Postgres per-card fan-out and answered 200; now it must fail, be counted on
// pulse_dashboard_engine_error_total, and never run the Postgres path.
//
// MUTATION CHECK: replacing the raw-engine branch's `return nil, snapshotAt, dashboardCHFailed(...)`
// with the old fall-through makes this request answer 200 from Postgres and fails the test.
func TestDashboardClickHouseQueryFailureIsAnErrorNeverPostgres(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping integration test")
	}
	addr, _, _, dashUser, dashPass := e2eCHEnv(t)
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	dashboardCache, _, _ := newWarmerDeps(t)

	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)
	if _, err := db.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp)
		VALUES (gen_random_uuid(), $1, $2, 'pageview', '/pul16-postgres-has-data', 'desktop', now())`,
		site.ID, "pul16-session-"+site.ID); err != nil {
		t.Fatalf("seed pageview: %v", err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })

	cc := chdash.Open(chdash.Config{
		PreCutWatermark: precut.Watermark,
		Addr:            []string{addr}, Database: "pulse", Username: dashUser, Password: dashPass,
		MaxOpenConns: 2, MaxIdleConns: 2, ConnMaxLifetime: time.Minute, DialTimeout: 2 * time.Second,
		MaxQueryMemoryBytes: 1,
	})
	t.Cleanup(func() { _ = cc.Close() })
	cc.StartAvailabilityProbe(25*time.Millisecond, 2*time.Second)
	for deadline := time.Now().Add(5 * time.Second); !cc.Available() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if !cc.Available() {
		t.Fatal("setup: the ClickHouse client never became Available()")
	}
	prev := dashboardEngineConfig()
	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "clickhouse", Client: cc, CHTimeout: 5 * time.Second, WatermarkBudget: time.Second})
	t.Cleanup(func() { SetDashboardEngineConfig(prev) })

	errBefore := 0.0
	for _, r := range []string{"memory_limit", "stale_watermark", "ch_error", "config", "timeout", "busy", "unavailable", "too_many_rows"} {
		errBefore += testutil.ToFloat64(metrics.DashboardEngineErrorTotal.WithLabelValues(r))
	}
	ineligibleBefore := testutil.ToFloat64(metrics.DashboardEngineFallbackTotal.WithLabelValues("ineligible_shape"))

	r := gin.New()
	r.Use(setOrg(orgID))
	r.GET("/sites/:id/dashboard", ReadReplicaMiddleware(db), GetDashboardHandler(db, dashboardCache))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+site.ID+"/dashboard?period=today&interval=hour&limit=10", nil))

	if w.Code == http.StatusOK {
		t.Fatalf("GET /dashboard with every ClickHouse query failing returned 200 %q — served by Postgres", w.Body.String())
	}
	if strings.Contains(w.Body.String(), "pul16-postgres-has-data") {
		t.Error("the response carries the Postgres data")
	}
	errAfter := 0.0
	for _, r := range []string{"memory_limit", "stale_watermark", "ch_error", "config", "timeout", "busy", "unavailable", "too_many_rows"} {
		errAfter += testutil.ToFloat64(metrics.DashboardEngineErrorTotal.WithLabelValues(r))
	}
	if errAfter != errBefore+1 {
		t.Errorf("pulse_dashboard_engine_error_total rose by %v, want exactly 1", errAfter-errBefore)
	}
	if got := testutil.ToFloat64(metrics.DashboardEngineFallbackTotal.WithLabelValues("ineligible_shape")); got != ineligibleBefore {
		t.Errorf("the Postgres per-card path ran (ineligible_shape %v -> %v)", ineligibleBefore, got)
	}
}
