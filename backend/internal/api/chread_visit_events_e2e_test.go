package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// PULSE-306 — GET /sites/:id/visitors/:key/visits/:visitKey/events (the visit trail) reaches
// ClickHouse through the router under CH_READ_VISITORS, and only then. One pageview of a hex
// session is in both engines; a second step of the same visit is in ClickHouse ONLY, so its row in
// the response proves the answer came from ClickHouse, which a silent Postgres fallback could
// never produce. Exactness is TestCHVisitorEventsEquivalence's job; this proves the WIRING, the
// handler's surface tag included.
// Mutation check: passing c.Request.Context() (untagged) to ListVisitEvents in
// GetVisitEventsHandler fails the "on" case.
func TestVisitEventsRouteThroughClickHouse(t *testing.T) {
	statsE2EResetRouter(t)
	db, orgID, siteID, cc, _ := statsE2ESetup(t, 0)
	chAddr, writerUser, writerPass, _, _ := e2eCHEnv(t)
	ch := e2eCHRawConn(t, chAddr, writerUser, writerPass)
	ctx := context.Background()

	if _, err := db.DB().ExecContext(ctx, `UPDATE sites SET visitor_views_enabled = true WHERE id = $1`, siteID); err != nil {
		t.Fatal(err)
	}
	session := strings.Repeat("e", 31) + "1"
	ts := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
	if _, err := db.DB().ExecContext(ctx, `
		INSERT INTO events (id, site_id, session_id, visitor_id, event_name, path, device_type, timestamp)
		VALUES (gen_random_uuid(), $1, $2, $2, 'pageview', '/pulse306-trail-both', 'desktop', $3)`,
		siteID, session, ts); err != nil {
		t.Fatal(err)
	}
	e2eInsertCHOnlyReferredEvent(t, ctx, ch, siteID, session, "/pulse306-trail-both", "")
	const marker = "/pulse306-trail-chonly"
	e2eInsertCHOnlyEvent(t, ctx, ch, siteID, session, marker)

	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "clickhouse", Client: cc, CHTimeout: 5 * time.Second, WatermarkBudget: time.Second})
	database.SetVisitorCHArms(cc.VisitorCHArms(5*time.Second, time.Second))
	t.Cleanup(func() { database.SetVisitorCHArms(nil) })

	get := func() []database.VisitEvent {
		t.Helper()
		r := gin.New()
		r.Use(setOrg(orgID))
		r.GET("/sites/:id/visitors/:key/visits/:visitKey/events", GetVisitEventsHandler(db))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet,
			"/sites/"+siteID+"/visitors/"+session+"/visits/"+session+":1/events"+rangeQuery(), nil))
		if w.Code != http.StatusOK {
			t.Fatalf("GET visit events: status %d, body %s", w.Code, w.Body.String())
		}
		var resp struct {
			Events []database.VisitEvent `json:"events"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v (body %s)", err, w.Body.String())
		}
		return resp.Events
	}
	has := func(rows []database.VisitEvent) bool {
		for _, e := range rows {
			if e.Path != nil && *e.Path == marker {
				return true
			}
		}
		return false
	}
	install := func(surfaces map[string]config.CHReadMode) {
		router := chread.NewClient(chread.Config{Client: cc, Surfaces: surfaces})
		database.SetCHReadModeResolver(router)
		SetCHReadRouterClient(router)
	}

	// Off: the Postgres statement, which has never seen the ClickHouse-only step.
	install(map[string]config.CHReadMode{})
	if rows := get(); has(rows) || len(rows) == 0 {
		t.Fatalf("CH_READ_VISITORS off: events %+v — want the Postgres trail (non-empty, no ClickHouse-only step)", rows)
	}

	// On: ClickHouse answers, the ClickHouse-only step is there, and the router counted it.
	install(map[string]config.CHReadMode{database.CHVisitorsSurface: config.CHReadOn})
	before := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHVisitorsSurface, "clickhouse", "ok"))
	if rows := get(); !has(rows) {
		t.Fatalf("CH_READ_VISITORS on: events %+v lack the ClickHouse-only step — not served by ClickHouse", rows)
	}
	if after := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHVisitorsSurface, "clickhouse", "ok")); after <= before {
		t.Fatal("pulse_analytics_read_total{surface=visitors,engine=clickhouse,result=ok} did not rise")
	}
}
