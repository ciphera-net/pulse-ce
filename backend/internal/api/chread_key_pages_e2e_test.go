package api

import (
	"context"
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

// PULSE-236 C3 — the API-key pages export (GET /api/public/v1/sites/:id/export/pages) reaches
// ClickHouse through the router under CH_READ_PUBLIC_API, its consumer's flag, and only then.
// Same proof as the other route tests: a ClickHouse-ONLY marker pageview on its own path appears in
// the export only when ClickHouse answered. Exactness of the rows is
// TestCHKeyPagesExportEquivalence's job; this proves the WIRING, through the real handler.
// Mutation checks: dropping the handler's WithCHConsumer mark, or calling GetTopPagesWithVisitors
// directly in writeAPIKeyPagesExport, fails the "on" case.
func TestKeyPagesExportRoutesThroughClickHouse(t *testing.T) {
	statsE2EResetRouter(t)
	db, orgID, siteID, cc, _ := statsE2ESetup(t, 0)
	chAddr, writerUser, writerPass, _, _ := e2eCHEnv(t)
	ch := e2eCHRawConn(t, chAddr, writerUser, writerPass)
	const marker = "/pulse-c3-key-pages-chonly"
	e2eInsertCHOnlyEvent(t, context.Background(), ch, siteID, "pulse-c3-chonly-"+siteID, marker)

	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "clickhouse", Client: cc, CHTimeout: 5 * time.Second, WatermarkBudget: time.Second})

	site, err := db.GetSiteByID(context.Background(), siteID)
	if err != nil {
		t.Fatalf("GetSiteByID: %v", err)
	}
	loc, err := time.LoadLocation(EffectiveSiteTimezone(site))
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	day := time.Now().In(loc).Format("2006-01-02")

	get := func() string {
		t.Helper()
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set(ctxAPIKey, &database.APIKey{ID: "c3-test-key", OrganizationID: orgID, ScopeAllSites: true})
			c.Next()
		})
		r.GET("/api/public/v1/sites/:id/export/pages", APIKeyExportPagesHandler(db))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/public/v1/sites/"+siteID+"/export/pages?from="+day+"&to="+day, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("GET export/pages: status %d, body %s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	install := func(surfaces map[string]config.CHReadMode) {
		router := chread.NewClient(chread.Config{Client: cc, Surfaces: surfaces})
		database.SetCHReadModeResolver(router)
		SetCHReadRouterClient(router)
	}

	// Off: the Postgres leaf, which has never seen the marker.
	install(map[string]config.CHReadMode{})
	if body := get(); strings.Contains(body, marker) {
		t.Fatalf("CH_READ_PUBLIC_API off: the export contains the ClickHouse-only path — it was routed\n%s", body)
	}

	// The Pages table's own flag does not govern this consumer.
	install(map[string]config.CHReadMode{CHPagesTableSurface: config.CHReadOn})
	if body := get(); strings.Contains(body, marker) {
		t.Fatalf("only CH_READ_PAGES_TABLE on: the export was routed — its consumer flag is CH_READ_PUBLIC_API\n%s", body)
	}

	// On: ClickHouse answers, the marker is there, and the router counted it under public_api.
	install(map[string]config.CHReadMode{CHPublicAPISurface: config.CHReadOn})
	before := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(CHPublicAPISurface, "clickhouse", "ok"))
	if body := get(); !strings.Contains(body, marker) {
		t.Fatalf("CH_READ_PUBLIC_API on: the export lacks the ClickHouse-only path — not served by ClickHouse\n%s", body)
	}
	if after := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(CHPublicAPISurface, "clickhouse", "ok")); after <= before {
		t.Fatal("pulse_analytics_read_total{surface=public_api,engine=clickhouse,result=ok} did not rise")
	}
}
