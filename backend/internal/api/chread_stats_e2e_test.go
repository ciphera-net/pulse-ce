package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	_ "github.com/lib/pq"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/cdc"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// PULSE-282 Track A4/A13 — end-to-end regression: GetStatsHandler actually reaches ClickHouse
// through the router, and falls OPEN (never a 500) when the row guard refuses.
// ══════════════════════════════════════════════════════════════════════════════════════════════
//
// internal/database/chread_equivalence_harness_test.go and chdash_hardcases_test.go already prove
// the LEAF (GetStatsForDateRange/GetFilteredStatsForDateRange vs the dashboard statement's own
// headline card) is exact — single day, multi-day, filtered, DST, every guard mutation-checked.
// What NEITHER of those proves is that THIS surface's own wiring (chStatsEligible,
// chStatsSurfaceCtx, chStatsArm, the GetStatsHandler edit in stats.go) actually reaches the router
// end to end, through a real HTTP request — the same gap dashboard_engine_e2e_test.go's own header
// comment names for the dashboard build ("an empty-base-response regression shipped despite
// [the leaf-level] suite being green"). This file reuses that test's own helpers
// (e2eCHEnv/e2eCHRawConn/e2eCopyEventsIntoClickHouse/e2eInsertCHOnlyEvent, same package) rather
// than duplicating them.

// statsE2ESetup seeds one site with a shared pageview copied into both engines plus a ClickHouse-
// ONLY marker event (proof a response actually came from ClickHouse, not a silent Postgres
// fallback that would look identical on every other field), and returns a *chdash.Client already
// confirmed Available(). maxRows <= 0 leaves the row-count guard disabled (chdash.Config's own
// "zero means off" convention) — the row-guard test below passes a tiny positive cap instead.
func statsE2ESetup(t *testing.T, maxRows int) (db *database.Client, orgID, siteID string, cc *chdash.Client, pgPageviews int) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping integration test")
	}
	chAddr, writerUser, writerPass, dashUser, dashPass := e2eCHEnv(t)

	ctx := context.Background()
	db = dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)

	orgID = dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)
	siteID = site.ID

	if _, err := db.DB().ExecContext(ctx, `SELECT create_monthly_partition($1)`, 0); err != nil {
		t.Fatalf("create current month's events partition: %v", err)
	}

	sharedSessionID := "pulse282-stats-e2e-" + siteID
	if _, err := db.DB().ExecContext(ctx, `
		INSERT INTO events (id, site_id, session_id, visitor_id, event_name, path, device_type, timestamp)
		VALUES (gen_random_uuid(), $1, $2, $2, 'pageview', '/pulse282-stats-e2e', 'desktop', now())`,
		siteID, sharedSessionID); err != nil {
		t.Fatalf("seed shared pageview: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.DB().ExecContext(context.Background(), `DELETE FROM events WHERE site_id = $1`, siteID)
	})
	pgPageviews = 1

	chSchemaConn, err := cdc.ConnectClickHouse(ctx, &cdc.Config{
		ClickHouseAddr: chAddr, ClickHouseUser: writerUser, ClickHousePassword: writerPass, ClickHouseDatabase: "pulse",
	})
	if err != nil {
		t.Fatalf("connect clickhouse (writer, schema): %v", err)
	}
	if err := chSchemaConn.ApplySchema(ctx); err != nil {
		t.Fatalf("apply clickhouse schema: %v", err)
	}
	if err := chSchemaConn.Close(); err != nil {
		t.Fatalf("close schema connection: %v", err)
	}

	ch := e2eCHRawConn(t, chAddr, writerUser, writerPass)
	if n := e2eCopyEventsIntoClickHouse(t, ctx, db, ch, siteID); n == 0 {
		t.Fatal("e2eCopyEventsIntoClickHouse copied zero rows — the shared pageview did not make it into clickhouse")
	}

	if err := precut.StampAhead(ctx, ch, 0); err != nil {
		t.Fatalf("seed watermark: %v", err)
	}

	cc, err = chdash.NewClient(ctx, chdash.Config{
		PreCutWatermark: precut.Watermark,
		Addr:            []string{chAddr}, Database: "pulse", Username: dashUser, Password: dashPass,
		MaxOpenConns: 4, MaxIdleConns: 4, ConnMaxLifetime: time.Minute, DialTimeout: 5 * time.Second,
		MaxRows: maxRows,
	})
	if err != nil {
		t.Fatalf("chdash.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = cc.Close() })

	cc.StartAvailabilityProbe(25*time.Millisecond, 2*time.Second)
	deadline := time.Now().Add(5 * time.Second)
	for !cc.Available() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !cc.Available() {
		t.Fatal("setup: chdash.Client never became Available()")
	}
	return db, orgID, siteID, cc, pgPageviews
}

// statsE2EDoRequest issues GET /sites/:id/stats?period=today through db/orgID's real handler
// wiring and decodes the response.
func statsE2EDoRequest(t *testing.T, db *database.Client, orgID, siteID string) (int, statsResponse) {
	t.Helper()
	r := gin.New()
	r.Use(setOrg(orgID))
	r.GET("/sites/:id/stats", GetStatsHandler(db))

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/sites/"+siteID+"/stats?period=today", nil)
	r.ServeHTTP(w, req)
	var resp statsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response (status %d, body %s): %v", w.Code, w.Body.String(), err)
	}
	return w.Code, resp
}

// statsE2EResetRouter clears every piece of global router state this file's tests install, so
// a failure (or a passing test) never leaks configuration into another test in this package.
func statsE2EResetRouter(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		SetDashboardEngineConfig(DashboardEngineConfig{})
		database.SetCHReadModeResolver(nil)
		SetCHReadRouterClient(nil)
	})
}

// TestClickHouseStatsServesSameStatsAsPostgres proves the ROUTER wiring (chStatsSurfaceCtx ->
// database.RouteRead -> chStatsArm), not just the leaf: with CH_READ_STATS effectively "on" and a
// healthy engine, GET /sites/:id/stats must be answered by ClickHouse (the CH-only marker's
// pageview is counted — impossible under a silent Postgres fallback, which would report the
// baseline's own pageview count unchanged) and must agree with the Postgres baseline on every
// field that marker does not itself change.
func TestClickHouseStatsServesSameStatsAsPostgres(t *testing.T) {
	statsE2EResetRouter(t)
	db, orgID, siteID, cc, pgBaselinePageviews := statsE2ESetup(t, 0)

	chAddr, writerUser, writerPass, _, _ := e2eCHEnv(t)
	ch := e2eCHRawConn(t, chAddr, writerUser, writerPass)
	const chOnlyPath = "/pulse282-stats-e2e-chonly"
	e2eInsertCHOnlyEvent(t, context.Background(), ch, siteID, "pulse282-stats-e2e-chonly-"+siteID, chOnlyPath)

	// Baseline: postgres only (zero-value engine config, no router installed at all) — proves the
	// fixture itself is sane before anything resembling the feature under test runs.
	pgCode, pgResp := statsE2EDoRequest(t, db, orgID, siteID)
	if pgCode != http.StatusOK {
		t.Fatalf("postgres baseline returned %d", pgCode)
	}
	if pgResp.Stats == nil || pgResp.Stats.Pageviews != pgBaselinePageviews {
		t.Fatalf("postgres baseline pageviews = %+v, want %d — fixture bug, not yet exercising the router", pgResp.Stats, pgBaselinePageviews)
	}

	SetDashboardEngineConfig(DashboardEngineConfig{
		Mode: "clickhouse", Client: cc, CHTimeout: 5 * time.Second, WatermarkBudget: time.Second,
	})
	chReadClient := chread.NewClient(chread.Config{
		Client:   cc,
		Surfaces: map[string]config.CHReadMode{CHStatsSurface: config.CHReadOn},
	})
	database.SetCHReadModeResolver(chReadClient)
	SetCHReadRouterClient(chReadClient)

	okBefore := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(CHStatsSurface, "clickhouse", "ok"))

	chCode, chResp := statsE2EDoRequest(t, db, orgID, siteID)
	if chCode != http.StatusOK {
		t.Fatalf("clickhouse-served request returned %d: %+v", chCode, chResp)
	}
	if okAfter := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(CHStatsSurface, "clickhouse", "ok")); okAfter <= okBefore {
		t.Fatalf("pulse_analytics_read_total{surface=%q,engine=clickhouse,result=ok} did not rise — the ClickHouse arm was never actually attempted", CHStatsSurface)
	}
	if chResp.Stats == nil {
		t.Fatal("clickhouse-served response has no stats")
	}
	if want := pgBaselinePageviews + 1; chResp.Stats.Pageviews != want {
		t.Fatalf("clickhouse-served pageviews = %d, want %d (postgres baseline %d + the CH-only marker) — the marker is absent, which means this response was NOT actually served by ClickHouse (a silent postgres fallback would report %d instead)",
			chResp.Stats.Pageviews, want, pgBaselinePageviews, pgBaselinePageviews)
	}
	if chResp.Stats.Visitors != pgBaselinePageviews+1 {
		t.Errorf("clickhouse-served visitors = %d, want %d (one extra distinct session for the marker)", chResp.Stats.Visitors, pgBaselinePageviews+1)
	}
}

// TestClickHouseStatsRowGuardIsRefusedWithAClearError (PUL-16; replaces the fail-open test this
// file used to carry): with no Postgres fallback, a request over the row guard is answered 422
// ("choose a shorter range"), counted as a ClickHouse error, and NEVER served by Postgres. A
// chdash.Client whose MaxRows is capped BELOW this fixture's own row count refuses with
// chdash.ErrTooManyRows (checkRowGuard, reached through sharedBuildOrDirect -> cc.GetDashboardCH
// exactly as a real over-budget previous-period request would).
//
// MUTATION CHECK: restoring the Postgres fallback in routeRead's CHReadOn branch makes this
// request return 200 with the Postgres numbers and fails the test.
func TestClickHouseStatsRowGuardIsRefusedWithAClearError(t *testing.T) {
	statsE2EResetRouter(t)
	// MaxRows=1: the fixture seeds exactly one event (statsE2ESetup's own shared pageview) plus,
	// below, a SECOND event — two rows, one over the cap, guaranteeing checkRowGuard refuses
	// regardless of ClickHouse's own row-count estimation variance at tiny scale.
	db, orgID, siteID, cc, pgBaselinePageviews := statsE2ESetup(t, 1)

	chAddr, writerUser, writerPass, _, _ := e2eCHEnv(t)
	ch := e2eCHRawConn(t, chAddr, writerUser, writerPass)
	// A SECOND event, mirrored into BOTH engines (via a fresh Postgres row + a full re-copy) so
	// the Postgres oracle and the row-guard-refused ClickHouse count agree on what "the right
	// answer" is — this test is about the FALLBACK, not about proving a CH-only marker again.
	secondSession := "pulse282-stats-e2e-guard-" + siteID
	if _, err := db.DB().ExecContext(context.Background(), `
		INSERT INTO events (id, site_id, session_id, visitor_id, event_name, path, device_type, timestamp)
		VALUES (gen_random_uuid(), $1, $2, $2, 'pageview', '/pulse282-stats-e2e-guard', 'desktop', now())`,
		siteID, secondSession); err != nil {
		t.Fatalf("seed second pageview: %v", err)
	}
	if n := e2eCopyEventsIntoClickHouse(t, context.Background(), db, ch, siteID); n < 2 {
		t.Fatalf("e2eCopyEventsIntoClickHouse copied %d rows, want >= 2 (the guard needs a fixture over its own 1-row cap)", n)
	}
	wantPageviews := pgBaselinePageviews + 1

	pgCode, pgResp := statsE2EDoRequest(t, db, orgID, siteID)
	if pgCode != http.StatusOK || pgResp.Stats == nil || pgResp.Stats.Pageviews != wantPageviews {
		t.Fatalf("postgres baseline: code=%d stats=%+v, want 200 and pageviews=%d — fixture bug", pgCode, pgResp.Stats, wantPageviews)
	}

	SetDashboardEngineConfig(DashboardEngineConfig{
		Mode: "clickhouse", Client: cc, CHTimeout: 5 * time.Second, WatermarkBudget: time.Second,
	})
	chReadClient := chread.NewClient(chread.Config{
		Client:   cc,
		Surfaces: map[string]config.CHReadMode{CHStatsSurface: config.CHReadOn},
	})
	database.SetCHReadModeResolver(chReadClient)
	SetCHReadRouterClient(chReadClient)

	fallbackOKBefore := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(CHStatsSurface, "postgres", "fallback_ok"))
	chErrorBefore := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(CHStatsSurface, "clickhouse", "error"))

	rowGuardErrBefore := testutil.ToFloat64(metrics.AnalyticsReadErrorTotal.WithLabelValues(CHStatsSurface, "row_guard"))
	code, _ := statsE2EDoRequest(t, db, orgID, siteID)
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("row-guard-limited request returned %d, want 422 — with no Postgres fallback a request too large for ClickHouse must say so", code)
	}
	if after := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(CHStatsSurface, "clickhouse", "error")); after <= chErrorBefore {
		t.Error("pulse_analytics_read_total{engine=clickhouse,result=error} did not rise — the row guard was never actually reached (MaxRows may not be taking effect)")
	}
	if after := testutil.ToFloat64(metrics.AnalyticsReadErrorTotal.WithLabelValues(CHStatsSurface, "row_guard")); after <= rowGuardErrBefore {
		t.Error("pulse_analytics_read_error_total{class=row_guard} did not rise — the refusal was not counted as a named error")
	}
	if after := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(CHStatsSurface, "postgres", "fallback_ok")); after != fallbackOKBefore {
		t.Error("pulse_analytics_read_total{engine=postgres,result=fallback_ok} rose — the request was served by Postgres")
	}
	_ = wantPageviews // the fixture's own Postgres baseline above still proves the request shape
}
