package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// PULSE-236 A11 — GET /sites/:id/channels reaches ClickHouse through the router under
// CH_READ_LISTS, and only then. Reuses statsE2ESetup's fixture (one pageview in both engines, no
// referrer: channel "Direct") plus a ClickHouse-ONLY pageview from a search engine, which only
// ClickHouse can classify as "Organic Search": that row in the response is proof the answer came
// from ClickHouse, which a silent Postgres fallback could never produce. Exactness of the channel
// rows themselves is the dashboard equivalence suites' job (p224vCompareEverything compares
// Channels against GetChannelStats, ranked set and key order); this proves the WIRING.
// Mutation check: calling db.GetChannelStats directly in GetChannelsHandler fails the "on" case.
func TestChannelsRoutesThroughClickHouse(t *testing.T) {
	statsE2EResetRouter(t)
	db, orgID, siteID, cc, _ := statsE2ESetup(t, 0)
	chAddr, writerUser, writerPass, _, _ := e2eCHEnv(t)
	ch := e2eCHRawConn(t, chAddr, writerUser, writerPass)
	const marker = "Organic Search"
	e2eInsertCHOnlyReferredEvent(t, context.Background(), ch, siteID, "pulse-a11-chonly-"+siteID, "/pulse-a11-channels", "https://www.google.com/")

	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "clickhouse", Client: cc, CHTimeout: 5 * time.Second, WatermarkBudget: time.Second})

	get := func() []*database.ChannelStat {
		t.Helper()
		r := gin.New()
		r.Use(setOrg(orgID))
		r.GET("/sites/:id/channels", GetChannelsHandler(db))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+siteID+"/channels?period=today", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("GET channels: status %d, body %s", w.Code, w.Body.String())
		}
		var resp struct {
			Channels []*database.ChannelStat `json:"channels"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v (body %s)", err, w.Body.String())
		}
		return resp.Channels
	}
	has := func(rows []*database.ChannelStat) bool {
		for _, r := range rows {
			if r.Channel == marker {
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

	// Off: the Postgres leaf, which has never seen the search-referred pageview.
	install(map[string]config.CHReadMode{})
	if rows := get(); has(rows) || len(rows) == 0 {
		t.Fatalf("CH_READ_LISTS off: channels %+v — want the Postgres answer (non-empty, no %q)", rows, marker)
	}

	// On: ClickHouse answers, the ClickHouse-only channel is there, and the router counted it.
	install(map[string]config.CHReadMode{CHListsSurface: config.CHReadOn})
	before := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(CHListsSurface, "clickhouse", "ok"))
	if rows := get(); !has(rows) {
		t.Fatalf("CH_READ_LISTS on: channels %+v lack %q — not served by ClickHouse", rows, marker)
	}
	if after := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(CHListsSurface, "clickhouse", "ok")); after <= before {
		t.Fatal("pulse_analytics_read_total{surface=lists,engine=clickhouse,result=ok} did not rise")
	}
}

// e2eInsertCHOnlyReferredEvent is e2eInsertCHOnlyEvent with a referrer: one pageview written to
// ClickHouse only, so a row it alone produces proves which engine answered.
func e2eInsertCHOnlyReferredEvent(t *testing.T, ctx context.Context, ch *sql.DB, siteID, sessionID, path, referrer string) {
	t.Helper()
	insertSQL := `INSERT INTO pulse.events (` + e2eChEventCols + `, _version, _deleted) VALUES (
		?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	if _, err := ch.ExecContext(ctx, insertSQL,
		uuid.New().String(), siteID, sessionID, sessionID, "pageview",
		path, referrer,
		nil, nil, nil, "desktop", nil,
		nil, nil, nil, nil,
		nil, nil, nil, nil, nil,
		time.Now().UTC(), nil, nil, nil, nil,
		false, nil, uint64(1), uint8(0),
	); err != nil {
		t.Fatalf("e2eInsertCHOnlyReferredEvent: %v", err)
	}
}
