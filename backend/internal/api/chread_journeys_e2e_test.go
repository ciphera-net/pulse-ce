package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chjourneys"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// PUL-17 — the Journeys routes on the read router, end to end through the real handlers. The
// readers' correctness (filtered and unfiltered, replaced days, ties, both timezone sides) is
// internal/journeys' TestCHJourneysReadsMatchTheProducedSessions and
// TestCHJourneyFlowEqualsTheOracle; this proves the WIRING: the surface tag, database.RouteRead,
// the arms, the error mapping (Journeys have no Postgres implementation since session_flows /
// path_transitions were retired: anything not served by ClickHouse is the classified error), the
// data window's floor and the reset order.

type journeysE2E struct {
	db                   *database.Client
	orgID, siteID        string
	store                *chjourneys.Store
	cc                   *chdash.Client
	day, earlyDay        time.Time
	writerUser, writerPw string
}

func journeysE2ESetup(t *testing.T) journeysE2E {
	t.Helper()
	statsE2EResetRouter(t)
	chAddr, writerUser, writerPass, dashUser, dashPass := e2eCHEnv(t)
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)
	ctx := context.Background()
	if _, err := db.DB().Exec(`UPDATE sites SET timezone = 'UTC' WHERE id = $1`, site.ID); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -3)
	earlyDay := day.AddDate(0, 0, -2)

	// Postgres: the day's completion record, which a Journeys reset clears.
	if _, err := db.DB().Exec(`INSERT INTO journey_day_state (site_id, day, completed_at, sessions) VALUES ($1, $2::date, NOW(), 2)`,
		site.ID, day.Format("2006-01-02")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM journey_day_state WHERE site_id = $1`, site.ID)
	})

	// The writer identity under test: in CI the production-shaped user (cdc-test.yml).
	if u := os.Getenv("CLICKHOUSE_TEST_JOURNEYS_WRITER_USERNAME"); u != "" {
		writerUser, writerPass = u, os.Getenv("CLICKHOUSE_TEST_JOURNEYS_WRITER_PASSWORD")
	}
	store, err := chjourneys.Open(chjourneys.Config{Addr: []string{chAddr}, Database: "pulse", Username: writerUser, Password: writerPass})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.ApplySchema(ctx); err != nil {
		t.Fatal(err)
	}
	// ClickHouse: two sessions ("/" -> "/pricing" and a marker session), and an earlier day for
	// the data window's floor.
	if _, err := store.WriteDayRows(ctx, chjourneys.DayRows{SiteID: site.ID, Day: day,
		Flows: []chjourneys.FlowRow{
			{SessionID: "home-1", PageSequence: []string{"/", "/pricing"}, EntryPath: "/", ExitPath: "/pricing", Pageviews: 2},
			{SessionID: "ch-only", PageSequence: []string{"/ch-only-marker", "/x"}, EntryPath: "/ch-only-marker", ExitPath: "/x", Pageviews: 2},
		},
		Transitions: []chjourneys.TransitionRow{{FromPath: "/", ToPath: "/pricing", StepIndex: 0, SessionCount: 1},
			{FromPath: "/ch-only-marker", ToPath: "/x", StepIndex: 0, SessionCount: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.WriteDayRows(ctx, chjourneys.DayRows{SiteID: site.ID, Day: earlyDay,
		Flows: []chjourneys.FlowRow{{SessionID: "early", PageSequence: []string{"/early"}, EntryPath: "/early", ExitPath: "/early", Pageviews: 1}},
	}); err != nil {
		t.Fatal(err)
	}

	cc, err := chdash.NewClient(ctx, chdash.Config{PreCutWatermark: precut.Watermark, Addr: []string{chAddr}, Database: "pulse", Username: dashUser, Password: dashPass,
		MaxOpenConns: 4, MaxIdleConns: 4, ConnMaxLifetime: time.Minute, DialTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	cc.StartAvailabilityProbe(25*time.Millisecond, 2*time.Second)
	for deadline := time.Now().Add(5 * time.Second); !cc.Available() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if !cc.Available() {
		t.Fatal("chdash client never became available")
	}
	return journeysE2E{db: db, orgID: orgID, siteID: site.ID, store: store, cc: cc, day: day, earlyDay: earlyDay, writerUser: writerUser, writerPw: writerPass}
}

func (e journeysE2E) route(cc *chdash.Client, surfaces map[string]config.CHReadMode) {
	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "clickhouse", Client: cc, CHTimeout: 5 * time.Second, WatermarkBudget: time.Second})
	router := chread.NewClient(chread.Config{Client: cc, Surfaces: surfaces})
	database.SetCHReadModeResolver(router)
	SetCHReadRouterClient(router)
	database.SetJourneyFirstDayCHArm(cc.JourneyFirstDayCHArm(5 * time.Second))
}

func (e journeysE2E) get(t *testing.T, path string) (int, string, http.Header) {
	t.Helper()
	r := gin.New()
	r.Use(setOrg(e.orgID))
	r.GET("/sites/:id/journeys/entry-points", GetJourneyEntryPointsHandler(e.db))
	r.GET("/sites/:id/journeys/flow", GetJourneyFlowHandler(e.db))
	r.GET("/sites/:id/data-window", GetSiteDataWindowHandler(e.db))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+e.siteID+path, nil))
	return w.Code, w.Body.String(), w.Header()
}

func (e journeysE2E) dayQuery() string {
	d := e.day.Format("2006-01-02")
	return "start_date=" + d + "&end_date=" + d
}

func TestJourneysRouteThroughClickHouse(t *testing.T) {
	e := journeysE2ESetup(t)
	t.Cleanup(func() { database.SetJourneyFirstDayCHArm(nil) })

	// Off: there is no Postgres implementation — the classified error, never rows or an empty
	// chart; the data window gives Journeys no window and every other surface its own.
	e.route(e.cc, map[string]config.CHReadMode{})
	for _, path := range []string{"/journeys/flow?" + e.dayQuery(), "/journeys/entry-points?" + e.dayQuery()} {
		code, body, _ := e.get(t, path)
		if code != http.StatusInternalServerError || strings.Contains(body, "/ch-only-marker") || strings.Contains(body, "/pricing") {
			t.Fatalf("CH_READ_JOURNEYS_READ off, %s: %d %s — want the classified 500 and no rows", path, code, body)
		}
	}
	code, body, _ := e.get(t, "/data-window")
	if code != http.StatusOK || strings.Contains(body, `"journeys":{`) {
		t.Fatalf("CH_READ_JOURNEYS_READ off, data window: %d %s — want 200 with no Journeys window", code, body)
	}

	e.route(e.cc, map[string]config.CHReadMode{CHJourneysReadSurface: config.CHReadOn})
	okBefore := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(CHJourneysReadSurface, "clickhouse", "ok"))
	pgBefore := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(CHJourneysReadSurface, "postgres", "ok"))

	code, body, _ = e.get(t, "/journeys/entry-points?"+e.dayQuery())
	if code != http.StatusOK || !strings.Contains(body, `"path":"/ch-only-marker"`) || !strings.Contains(body, `"path":"/"`) {
		t.Fatalf("on, entry points: %d %s — want the marker", code, body)
	}
	// /journeys/flow, unfiltered (journey_transitions) and by entry page (journey_flows): the
	// marker is a top page of column 0, and the footer counts both sessions.
	code, body, _ = e.get(t, "/journeys/flow?depth=9&"+e.dayQuery())
	if code != http.StatusOK || !strings.Contains(body, `["/ch-only-marker",1]`) || !strings.Contains(body, `"total_sessions":2`) || !strings.Contains(body, `"depth":6`) {
		t.Fatalf("on, flow: %d %s — want the ClickHouse-only marker, two sessions and depth clamped to 6", code, body)
	}
	code, body, _ = e.get(t, "/journeys/flow?entry_path=%2Fch-only-marker&"+e.dayQuery())
	if code != http.StatusOK || !strings.Contains(body, `["/x",1]`) || strings.Contains(body, `"/pricing"`) {
		t.Fatalf("on, flow by entry page: %d %s — want only the marker session", code, body)
	}
	code, body, _ = e.get(t, "/data-window")
	var windows struct {
		Surfaces map[string]*database.DayWindow `json:"surfaces"`
	}
	if err := json.Unmarshal([]byte(body), &windows); err != nil || code != http.StatusOK {
		t.Fatalf("data window: %d %s (%v)", code, body, err)
	}
	if w := windows.Surfaces[string(database.SurfaceJourneys)]; w == nil || w.From != e.earlyDay.Format("2006-01-02") {
		t.Fatalf("data window journeys = %+v, want from %s (the ClickHouse-only earliest day)", w, e.earlyDay.Format("2006-01-02"))
	}
	// Four ClickHouse reads: the entry points, the two flows and the data window's floor.
	if got := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(CHJourneysReadSurface, "clickhouse", "ok")); got < okBefore+4 {
		t.Errorf("pulse_analytics_read_total{journeys_read,clickhouse,ok} rose by %v, want 4", got-okBefore)
	}
	if got := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(CHJourneysReadSurface, "postgres", "ok")); got != pgBefore {
		t.Errorf("a Postgres read ran with the surface on (%v -> %v)", pgBefore, got)
	}
}

// ClickHouse down with the surface on: 503 with Retry-After, never rows (PUL-16).
func TestJourneysWithClickHouseDownAnswer503NeverPostgres(t *testing.T) {
	e := journeysE2ESetup(t)
	down := chdash.Open(chdash.Config{PreCutWatermark: precut.Watermark, Addr: []string{"127.0.0.1:1"}, Database: "pulse",
		MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: time.Minute, DialTimeout: 200 * time.Millisecond})
	t.Cleanup(func() { _ = down.Close() })
	e.route(down, map[string]config.CHReadMode{CHJourneysReadSurface: config.CHReadOn})
	t.Cleanup(func() { database.SetJourneyFirstDayCHArm(nil) })
	for _, path := range []string{"/journeys/entry-points?" + e.dayQuery(), "/journeys/flow?" + e.dayQuery()} {
		code, body, hdr := e.get(t, path)
		if code != http.StatusServiceUnavailable || hdr.Get("Retry-After") == "" || strings.Contains(body, "/pricing") || strings.Contains(body, `"path":"/"`) {
			t.Errorf("%s with ClickHouse down: %d %s (Retry-After %q) — want 503, no rows", path, code, body, hdr.Get("Retry-After"))
		}
	}
}

// With no dashboard engine the read is counted ineligible and answered with the classified error:
// there is no other engine to serve it.
func TestJourneysWithoutTheEngineAreCountedIneligible(t *testing.T) {
	e := journeysE2ESetup(t)
	before := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(CHJourneysReadSurface))
	for _, path := range []string{"/journeys/entry-points?" + e.dayQuery(), "/journeys/flow?" + e.dayQuery()} {
		code, body, _ := e.get(t, path)
		if code != http.StatusInternalServerError || strings.Contains(body, "/ch-only-marker") || strings.Contains(body, "/pricing") {
			t.Fatalf("engine off, %s: %d %s — want the classified 500 and no rows", path, code, body)
		}
	}
	if got := testutil.ToFloat64(metrics.AnalyticsReadIneligibleTotal.WithLabelValues(CHJourneysReadSurface)); got != before+2 {
		t.Fatalf("pulse_analytics_read_ineligible_total{journeys_read} %v -> %v, want +2", before, got)
	}
}

// A Journeys reset clears ClickHouse BEFORE Postgres' completion record: a refused ClickHouse reset
// fails the request with journey_day_state untouched; an accepted one empties both.
func TestJourneysResetClearsClickHouseFirst(t *testing.T) {
	e := journeysE2ESetup(t)
	reset := func() int {
		r := gin.New()
		r.Use(setOrg(e.orgID))
		r.POST("/sites/:id/reset", ResetSiteDataHandler(e.db))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/sites/"+e.siteID+"/reset", bytes.NewBufferString(`{"modules":["journeys"]}`)))
		return w.Code
	}
	pgCompleted := func() int {
		var n int
		if err := e.db.DB().QueryRow(`SELECT count(*) FROM journey_day_state WHERE site_id = $1`, e.siteID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	chjourneys.SetWriter(failingResetWriter{Writer: e.store})
	t.Cleanup(func() { chjourneys.SetWriter(nil) })
	if code := reset(); code < 500 {
		t.Fatalf("reset with ClickHouse refusing answered %d, want a 5xx", code)
	}
	if pgCompleted() != 1 {
		t.Fatal("a reset ClickHouse refused still cleared journey_day_state")
	}

	chjourneys.SetWriter(e.store)
	if code := reset(); code != http.StatusOK {
		t.Fatalf("reset answered %d", code)
	}
	if pgCompleted() != 0 {
		t.Fatal("the reset left journey_day_state rows")
	}
	got, err := e.store.ReadDay(context.Background(), e.siteID, e.day)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Flows) != 0 {
		t.Fatalf("the reset left %d ClickHouse flows readable", len(got.Flows))
	}
}

type failingResetWriter struct{ chjourneys.Writer }

func (failingResetWriter) ResetSite(context.Context, string) error {
	return errors.New("clickhouse refused the reset")
}
