package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// PULSE-236 B1 — GET /sites/:id/pages/table reaches ClickHouse through the router under
// CH_READ_PAGES_TABLE, and only then. Reuses statsE2ESetup's fixture (one pageview in both
// engines) plus a ClickHouse-ONLY marker pageview on its own path: the marker's row in the
// response is proof the answer came from ClickHouse, which a silent Postgres fallback could never
// produce. Exactness of the rows themselves is the equivalence suites' job
// (TestCHPagesTableEquivalence, TestBuildAndMergePagesTableEquivalence); this proves the WIRING.
// Mutation check: calling db.GetPagesTable directly in GetPagesTableHandler fails the "on" case.
func TestPagesTableRoutesThroughClickHouse(t *testing.T) {
	statsE2EResetRouter(t)
	db, orgID, siteID, cc, _ := statsE2ESetup(t, 0)
	chAddr, writerUser, writerPass, _, _ := e2eCHEnv(t)
	ch := e2eCHRawConn(t, chAddr, writerUser, writerPass)
	const marker = "/pulse-b1-pages-table-chonly"
	e2eInsertCHOnlyEvent(t, context.Background(), ch, siteID, "pulse-b1-chonly-"+siteID, marker)

	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "clickhouse", Client: cc, CHTimeout: 5 * time.Second, WatermarkBudget: time.Second})

	get := func(query string) []*database.PageTableRow {
		t.Helper()
		r := gin.New()
		r.Use(setOrg(orgID))
		r.GET("/sites/:id/pages/table", GetPagesTableHandler(db))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+siteID+"/pages/table?"+query, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("GET pages/table?%s: status %d, body %s", query, w.Code, w.Body.String())
		}
		var resp struct {
			Pages []*database.PageTableRow `json:"pages"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v (body %s)", err, w.Body.String())
		}
		return resp.Pages
	}
	has := func(rows []*database.PageTableRow) bool {
		for _, r := range rows {
			if r.Path == marker {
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

	// Off: the Postgres leaf, which has never seen the marker.
	install(map[string]config.CHReadMode{})
	if rows := get("period=today"); has(rows) || len(rows) == 0 {
		t.Fatalf("CH_READ_PAGES_TABLE off: rows %+v — want the Postgres answer (non-empty, no ClickHouse-only path)", rows)
	}

	// On: ClickHouse answers, the marker is there, and the router counted it.
	install(map[string]config.CHReadMode{CHPagesTableSurface: config.CHReadOn})
	before := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(CHPagesTableSurface, "clickhouse", "ok"))
	if rows := get("period=today"); !has(rows) {
		t.Fatalf("CH_READ_PAGES_TABLE on: rows %+v lack the ClickHouse-only path — not served by ClickHouse", rows)
	}
	if after := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(CHPagesTableSurface, "clickhouse", "ok")); after <= before {
		t.Fatal("pulse_analytics_read_total{surface=pages_table,engine=clickhouse,result=ok} did not rise")
	}

	// A filtered request takes the raw arm with the filter applied: only the marker's path.
	filters := url.QueryEscape("page|is|" + marker)
	rows := get("period=today&filters=" + filters)
	if len(rows) != 1 || rows[0].Path != marker {
		t.Fatalf("filtered on page=%s: rows %+v, want exactly the marker's row from ClickHouse", marker, rows)
	}
}
