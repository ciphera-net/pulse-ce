package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// Decision D2 (17-08 funnels audit): funnel READS are org-strict, like
// the funnel CRUD always was. The old verifySiteAccess fell through to
// `site.IsPublic`, so any authenticated user in any org could read another
// tenant's funnel stats/trends/breakdown — with arbitrary `filters=`, which
// the authenticated surface honours — as long as the site was public and the
// funnel UUID known. This drives all four read endpoints from a foreign org
// against a PUBLIC site and requires 403 on every one.
//
// MUTATION CHECK: switch any handler back to verifySiteAccess and its request
// here returns 200 — red.
func TestFunnelReadsCrossTenantAreForbidden(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)

	orgA := dbtesting.SeedOrg(t, db)
	orgB := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgA)

	// The exact exposure case: the victim site is PUBLIC.
	if _, err := db.DB().Exec(`UPDATE sites SET is_public = true WHERE id = $1`, site.ID); err != nil {
		t.Fatalf("mark site public: %v", err)
	}

	steps := []database.FunnelStep{
		{Order: 0, Name: "Home", Value: "/", Type: "exact"},
		{Order: 1, Name: "Pricing", Value: "/pricing", Type: "exact"},
	}
	funnel, err := db.CreateFunnel(dbtesting.FixtureCtx(context.Background()), site.ID, "idor", "", steps)
	if err != nil {
		t.Fatalf("create funnel: %v", err)
	}

	// Router authenticated as orgB.
	router := gin.New()
	router.Use(setOrg(orgB))
	router.GET("/sites/:id/funnels/stats", GetAllFunnelStatsHandler(db))
	router.GET("/sites/:id/funnels/:funnelID/stats", GetFunnelStatsHandler(db))
	router.GET("/sites/:id/funnels/:funnelID/trends", GetFunnelTrendsHandler(db))
	router.GET("/sites/:id/funnels/:funnelID/breakdown", GetFunnelBreakdownHandler(db))

	paths := []string{
		"/sites/" + site.ID + "/funnels/stats?start_date=2026-08-01&end_date=2026-08-02",
		"/sites/" + site.ID + "/funnels/" + funnel.ID + "/stats?start_date=2026-08-01&end_date=2026-08-02",
		"/sites/" + site.ID + "/funnels/" + funnel.ID + "/trends?start_date=2026-08-01&end_date=2026-08-02",
		"/sites/" + site.ID + "/funnels/" + funnel.ID + "/breakdown?step=0&dimension=device&start_date=2026-08-01&end_date=2026-08-02",
	}
	for _, path := range paths {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusForbidden {
			t.Errorf("%s: got %d, want 403 — a public site must not open funnel reads to other tenants", path, w.Code)
		}
	}
}
