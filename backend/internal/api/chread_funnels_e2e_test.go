package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// PULSE-236 Track D — GET /sites/:id/funnels/:fid/stats tags its request for the funnel seam, so
// with CH_READ_FUNNELS on (and the arm installed, as cmd/server does) its live scans run on
// ClickHouse. A one-step funnel on a ClickHouse-ONLY marker pageview's path: 0 visitors from
// Postgres, 1 from ClickHouse. Exactness is TestCHFunnelDayStatsEquivalence's and
// TestCHFunnelReadsThroughRouterEqualPostgres' job; this proves the handler's WIRING.
// Mutation check: passing c.Request.Context() untagged to GetFunnelStats fails the "on" case.
func TestFunnelStatsRoutesThroughClickHouse(t *testing.T) {
	statsE2EResetRouter(t)
	db, orgID, siteID, cc, _ := statsE2ESetup(t, 0)
	chAddr, writerUser, writerPass, _, _ := e2eCHEnv(t)
	ch := e2eCHRawConn(t, chAddr, writerUser, writerPass)
	const marker = "/pulse-fn-funnel-chonly"
	e2eInsertCHOnlyEvent(t, context.Background(), ch, siteID, "pulse-fn-chonly-"+siteID, marker)

	funnel, err := db.CreateFunnel(dbtesting.FixtureCtx(context.Background()), siteID, "funnel-routing-e2e", "", []database.FunnelStep{{Value: marker, Type: "exact"}})
	if err != nil {
		t.Fatalf("CreateFunnel: %v", err)
	}
	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "clickhouse", Client: cc, CHTimeout: 5 * time.Second, WatermarkBudget: time.Second})
	database.SetFunnelCHArms(cc.FunnelCHArms(5*time.Second, time.Second))
	t.Cleanup(func() { database.SetFunnelCHArms(nil) })
	install := func(surfaces map[string]config.CHReadMode) {
		router := chread.NewClient(chread.Config{Client: cc, Surfaces: surfaces})
		database.SetCHReadModeResolver(router)
		SetCHReadRouterClient(router)
	}
	entered := func() int {
		t.Helper()
		r := gin.New()
		r.Use(setOrg(orgID))
		r.GET("/sites/:id/funnels/:funnelID/stats", GetFunnelStatsHandler(db))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+siteID+"/funnels/"+funnel.ID+"/stats?period=today", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("funnel stats: status %d, body %s", w.Code, w.Body.String())
		}
		var stats database.FunnelStats
		if err := json.Unmarshal(w.Body.Bytes(), &stats); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(stats.Steps) != 1 {
			t.Fatalf("steps = %d, want 1", len(stats.Steps))
		}
		return stats.Steps[0].Visitors
	}

	install(map[string]config.CHReadMode{})
	if got := entered(); got != 0 {
		t.Fatalf("CH_READ_FUNNELS off: %d entered, want 0 (Postgres never saw the marker)", got)
	}
	install(map[string]config.CHReadMode{database.CHFunnelsSurface: config.CHReadOn})
	if got := entered(); got != 1 {
		t.Fatalf("CH_READ_FUNNELS on: %d entered, want 1 (the ClickHouse-only marker's session)", got)
	}
}
