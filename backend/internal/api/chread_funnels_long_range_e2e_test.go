package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// 16-11-2026: funnel reads past DASHBOARD_CH_MAX_RANGE. Since the ingest cut every funnel read over the range gate
// (745 h in production) was refused before it ran: All time on the Funnels page and the dashboard's Funnels tab
// answered 422. With the gate at 48 h here and Postgres events retired, as in production:
//   - a 10-day UNFILTERED list read (funnel_daily plus one live scan per other day) answers, the ClickHouse-only
//     marker's one entrant counted;
//   - a FILTERED read of the same range (one scan of the whole window) answers within the scan budget, and 422
//     "This range is too large to break down" over it.
//
// Mutation checks: the range rule back in chFunnelsEligible fails the unfiltered case (422); the guard taken out of
// FunnelCHArmsWithScanGuard fails the over-budget case (200).
func TestFunnelListPastTheRangeGateOnClickHouse(t *testing.T) {
	statsE2EResetRouter(t)
	db, orgID, siteID, cc, _ := statsE2ESetup(t, 0)
	chAddr, writerUser, writerPass, _, _ := e2eCHEnv(t)
	ch := e2eCHRawConn(t, chAddr, writerUser, writerPass)
	const marker = "/pulse-fn-funnel-long-range"
	e2eInsertCHOnlyEvent(t, context.Background(), ch, siteID, "pulse-fn-long-"+siteID, marker)
	funnel, err := db.CreateFunnel(dbtesting.FixtureCtx(context.Background()), siteID, "funnel-long-range-e2e", "", []database.FunnelStep{{Value: marker, Type: "exact"}})
	if err != nil {
		t.Fatalf("CreateFunnel: %v", err)
	}

	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "clickhouse", Client: cc, CHTimeout: 5 * time.Second, WatermarkBudget: time.Second})
	const gate = 48 * time.Hour
	SetDashboardCHGateConfig(gate, 0, 500*time.Millisecond)
	t.Cleanup(func() { SetDashboardCHGateConfig(25*time.Hour, 0, 500*time.Millisecond) })
	database.SetPostgresEventsRetired(true)
	t.Cleanup(func() { database.SetPostgresEventsRetired(false) })
	router := chread.NewClient(chread.Config{Client: cc, Surfaces: map[string]config.CHReadMode{database.CHFunnelsSurface: config.CHReadOn}})
	database.SetCHReadModeResolver(router)
	SetCHReadRouterClient(router)
	budget := func(rows int64) {
		database.SetFunnelCHArms(cc.FunnelCHArmsWithScanGuard(5*time.Second, time.Second, gate, rows))
	}
	t.Cleanup(func() { database.SetFunnelCHArms(nil) })

	list := func(filters string) (int, int, string) {
		t.Helper()
		r := gin.New()
		r.Use(setOrg(orgID))
		r.GET("/sites/:id/funnels/stats", GetAllFunnelStatsHandler(db))
		today := time.Now().UTC()
		q := url.Values{"start_date": {today.AddDate(0, 0, -9).Format("2006-01-02")}, "end_date": {today.Format("2006-01-02")}}
		if filters != "" {
			q.Set("filters", filters)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+siteID+"/funnels/stats?"+q.Encode(), nil))
		if w.Code != http.StatusOK {
			return w.Code, -1, w.Body.String()
		}
		var body struct {
			Stats map[string]database.FunnelStats `json:"stats"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		steps := body.Stats[funnel.ID].Steps
		if len(steps) != 1 {
			t.Fatalf("steps = %d, want 1 (body %s)", len(steps), w.Body.String())
		}
		return w.Code, steps[0].Visitors, ""
	}

	// No scan budget at all: only a scan of a whole long window is refused, never the day-by-day read.
	budget(0)
	if code, entered, body := list(""); code != http.StatusOK || entered != 1 {
		t.Fatalf("unfiltered 10 days over a %s gate: status %d, %d entered (%s); want 200 and 1", gate, code, entered, body)
	}
	const filter = "v2:device|is|desktop"
	code, _, body := list(filter)
	if code != http.StatusUnprocessableEntity || !strings.Contains(body, "This range is too large to break down") {
		t.Fatalf("filtered 10 days with no scan budget: status %d (%s); want 422 asking for a shorter range", code, body)
	}
	// Within the budget, the filtered whole-window scan answers.
	budget(1_000_000)
	if code, entered, body := list(filter); code != http.StatusOK || entered != 1 {
		t.Fatalf("filtered 10 days within the scan budget: status %d, %d entered (%s); want 200 and 1", code, entered, body)
	}
}
