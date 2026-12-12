package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestDashboardReadsCrossTenantAreForbidden generalises the funnels D2 fix
// (TestFunnelReadsCrossTenantAreForbidden) to the rest of the dashboard read path.
//
// verifySiteAccess grants a PUBLIC site to any authenticated caller through its
// is_public fall-through — including a caller from another organization. On the
// authenticated /api/v1 group ParseFilters honoured `filters=`, so that caller could
// read, and arbitrarily pivot, another tenant's public site.
// Every dimension / split / campaigns / export / journeys handler that is NOT one of
// the four anonymous share endpoints now uses verifySiteOwnership and must return 403
// to a foreign org, exactly as the funnel reads do.
//
// The four genuine share endpoints (stats, daily, realtime, dashboard) still serve a
// public site to a non-member — but as public-scoped content (unfiltered, fixed
// windows); that half is covered by the public_surface unit tests.
//
// MUTATION CHECK: switch any handler below back to verifySiteAccess and its request
// here returns 200 — red.
func TestDashboardReadsCrossTenantAreForbidden(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)

	orgA := dbtesting.SeedOrg(t, db)
	orgB := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgA)

	// The exact exposure case: the victim site is PUBLIC.
	if _, err := db.DB().Exec(`UPDATE sites SET is_public = true WHERE id = $1`, site.ID); err != nil {
		t.Fatalf("mark site public: %v", err)
	}

	// Router authenticated as orgB (a different tenant), like verifySiteAccess sees it.
	router := gin.New()
	router.Use(setOrg(orgB))
	router.GET("/sites/:id/pages", GetTopPagesHandler(db))
	router.GET("/sites/:id/countries", GetCountriesHandler(db))
	router.GET("/sites/:id/browsers", GetBrowsersHandler(db))
	router.GET("/sites/:id/channels", GetChannelsHandler(db))
	router.GET("/sites/:id/screen-resolutions", GetScreenResolutionsHandler(db))
	router.GET("/sites/:id/entry-pages", GetEntryPagesHandler(db))
	router.GET("/sites/:id/campaigns", GetCampaignsHandler(db))
	router.GET("/sites/:id/journeys/flow", GetJourneyFlowHandler(db))
	router.GET("/sites/:id/export/daily", ExportDailyHandler(db))
	router.GET("/sites/:id/export/pages", ExportPagesHandler(db))
	router.GET("/sites/:id/export", ExportSiteHandler(db))

	q := "?start_date=2026-08-01&end_date=2026-08-02"
	paths := []string{
		"/sites/" + site.ID + "/pages" + q,
		"/sites/" + site.ID + "/countries" + q,
		"/sites/" + site.ID + "/browsers" + q,
		"/sites/" + site.ID + "/channels" + q,
		"/sites/" + site.ID + "/screen-resolutions" + q,
		"/sites/" + site.ID + "/entry-pages" + q,
		"/sites/" + site.ID + "/campaigns" + q,
		"/sites/" + site.ID + "/journeys/flow" + q,
		"/sites/" + site.ID + "/export/daily" + q,
		"/sites/" + site.ID + "/export/pages" + q,
		"/sites/" + site.ID + "/export?tables=pages&from=2026-08-01&to=2026-08-02",
	}
	for _, path := range paths {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusForbidden {
			t.Errorf("%s: got %d, want 403 — a public site must not open this read to another tenant", path, w.Code)
		}
	}
}

// TestDashboardMemberReadIsAllowed is the other half: a member of the owning org must
// still reach these handlers (they return 200 on an empty seeded site). Without this,
// the test above is satisfied by a handler that 403s everyone.
func TestDashboardMemberReadIsAllowed(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)

	orgA := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgA)

	router := gin.New()
	router.Use(setOrg(orgA)) // same org as the site owner
	router.GET("/sites/:id/pages", GetTopPagesHandler(db))
	router.GET("/sites/:id/countries", GetCountriesHandler(db))
	// Journeys are read from ClickHouse only (there is none here): the route's real access check,
	// with a stand-in for its ClickHouse read (mockJourneyStore's empty flow).
	router.GET("/sites/:id/journeys/flow", journeyFlowHandler(db, &mockJourneyStore{}))

	for _, p := range []string{"/pages", "/countries", "/journeys/flow"} {
		path := "/sites/" + site.ID + p + "?start_date=2026-08-01&end_date=2026-08-02"
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK {
			t.Errorf("%s: member read got %d, want 200 — the ownership check is rejecting the owner", path, w.Code)
		}
	}
}
