package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// The batched list-stats route uses a static "stats" segment where its
// siblings use a :funnelID param. gin resolves the static child first; this
// locks that behavior so a router upgrade cannot silently reroute the batch
// endpoint into the per-funnel handler (which would then try to parse
// funnelID="stats" as a UUID and 400 every list poll).
func TestFunnelBatchRouteWinsOverParam(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	var hit string
	r.GET("/sites/:id/funnels/stats", func(c *gin.Context) { hit = "batch"; c.Status(http.StatusOK) })
	r.GET("/sites/:id/funnels/:funnelID/stats", func(c *gin.Context) { hit = "single"; c.Status(http.StatusOK) })

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/abc/funnels/stats", nil))
	if w.Code != http.StatusOK || hit != "batch" {
		t.Fatalf("/funnels/stats routed to %q (status %d), want the batch handler", hit, w.Code)
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/abc/funnels/1f7/stats", nil))
	if w.Code != http.StatusOK || hit != "single" {
		t.Fatalf("/funnels/:funnelID/stats routed to %q (status %d), want the single handler", hit, w.Code)
	}
}
