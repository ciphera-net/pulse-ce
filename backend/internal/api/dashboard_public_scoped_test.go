package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/cache"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestShareHandlersArePublicScopedForCrossTenant drives the REAL share handlers through
// the REAL verifySiteAccess, as a cross-tenant caller (org B viewing org A's public
// site). It is the end-to-end statement of the four gates the unit tests only exercise
// against a hand-set membership marker — and it is what kills the mutants that survived
// the first pass (memberGrant→true; the handlers bypassing resolvePublicScopedRange /
// clampPublicScopedInterval / the forced limit).
//
// Because access is granted by the is_public fall-through, markSiteMember(false) fires
// and every gate engages: filters refused (F3), arbitrary range refused (F1), interval
// clamped to day (F2), row limit forced (F19).
func TestShareHandlersArePublicScopedForCrossTenant(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)

	orgA := dbtesting.SeedOrg(t, db)
	orgB := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgA)
	if _, err := db.DB().Exec(`UPDATE sites SET is_public = true, timezone = 'UTC' WHERE id = $1`, site.ID); err != nil {
		t.Fatalf("mark public: %v", err)
	}

	// GetStats + GetDaily need no cache. Authenticated as the FOREIGN org B.
	r := gin.New()
	r.Use(setOrg(orgB))
	r.GET("/sites/:id/stats", GetStatsHandler(db))
	r.GET("/sites/:id/daily", GetDailyStatsHandler(db))

	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w
	}

	// F3 (M8b): a filter must be refused — if the cross-org grant were counted as
	// membership, this would be honoured and the caller could pivot to one visitor.
	if w := get("/sites/" + site.ID + "/stats?filters=v2:country|is|US"); w.Code != http.StatusBadRequest {
		t.Errorf("cross-tenant filter got %d, want 400 — the cross-org caller is being treated as a member", w.Code)
	}
	// F1 (M4): an arbitrary date range must be refused.
	if w := get("/sites/" + site.ID + "/stats?start_date=2026-08-01&end_date=2026-08-02"); w.Code != http.StatusBadRequest {
		t.Errorf("cross-tenant arbitrary range got %d, want 400 — the cross-tenant caller can choose its own window", w.Code)
	}
	// F1 allowlist: a non-allowlisted period must be refused.
	if w := get("/sites/" + site.ID + "/stats?period=1h"); w.Code != http.StatusBadRequest {
		t.Errorf("cross-tenant period=1h got %d, want 400 — the period allowlist is not enforced", w.Code)
	}
	// A plain allowlisted request still succeeds (the surface is not broken).
	if w := get("/sites/" + site.ID + "/stats?period=30d"); w.Code != http.StatusOK {
		t.Errorf("cross-tenant period=30d got %d, want 200 (public-scoped read)", w.Code)
	}

	// F2 (M5b): interval=minute must be clamped to day. With no events the day series
	// is 30 buckets; an unclamped minute series over 30 days would be ~43,200 (and here
	// it would 400 on the interval-span cap first) — either way, day granularity means
	// the bucket count stays small.
	w := get("/sites/" + site.ID + "/daily?period=30d&interval=minute")
	if w.Code != http.StatusOK {
		t.Fatalf("cross-tenant daily got %d, want 200: %s", w.Code, w.Body.String())
	}
	var daily struct {
		Stats []map[string]any `json:"stats"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &daily); err != nil {
		t.Fatalf("unmarshal daily: %v", err)
	}
	if len(daily.Stats) > 40 {
		t.Errorf("cross-tenant daily?interval=minute returned %d buckets — the interval was NOT clamped to day (F2 open)", len(daily.Stats))
	}

	// F19 (M6b): seed 11 pages each with 5 visitors, then the
	// public-scoped dashboard must return exactly publicShareRowLimit rows, not 11 —
	// proving `limit` is forced to the share page's ten, whatever the caller asks for.
	seedFlooredSurvivingPages(t, db, site.ID, 11, 5)

	mr := miniredis.RunT(t)
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rc.Close()
	dc := cache.NewDashboardCache(rc)

	rd := gin.New()
	rd.Use(setOrg(orgB))
	rd.GET("/sites/:id/dashboard", GetDashboardHandler(db, dc))

	wd := httptest.NewRecorder()
	rd.ServeHTTP(wd, httptest.NewRequest(http.MethodGet, "/sites/"+site.ID+"/dashboard?period=30d&limit=1000", nil))
	if wd.Code != http.StatusOK {
		t.Fatalf("cross-tenant dashboard got %d, want 200: %s", wd.Code, wd.Body.String())
	}
	var dash struct {
		TopPages []map[string]any `json:"top_pages"`
	}
	if err := json.Unmarshal(wd.Body.Bytes(), &dash); err != nil {
		t.Fatalf("unmarshal dashboard: %v", err)
	}
	// F19 (M6b) AND F3 (M8b): the limit is forced to publicShareRowLimit for a public-scoped
	// read. If the cross-org grant were counted as membership, the limit would NOT be
	// forced and all 11 seeded pages would come back. (Since D8, 21-10-2026 every caller gets the
	// same payload for the same cache key, TestRespondDashboardServesEveryCallerTheSameBody; the
	// row limit is decided upstream of that.)
	if len(dash.TopPages) != publicShareRowLimit {
		t.Errorf("cross-tenant dashboard?limit=1000 returned %d pages, want exactly %d — the row limit is NOT forced (F19 / cross-tenant read open)", len(dash.TopPages), publicShareRowLimit)
	}
}

// seedFlooredSurvivingPages inserts `pages` distinct paths, each visited by `visitors`
// distinct sessions today, so the only thing that can trim the returned list is the row
// limit. (It dates from the n>=5 floor, removed on 21-10-2026: every page then cleared it.)
func seedFlooredSurvivingPages(t *testing.T, db *database.Client, siteID string, pages, visitors int) {
	t.Helper()
	for p := 0; p < pages; p++ {
		path := fmt.Sprintf("/p%02d", p)
		for v := 0; v < visitors; v++ {
			sess := fmt.Sprintf("sess-%02d-%02d", p, v)
			if _, err := db.DB().Exec(`
				INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp, excluded)
				VALUES (gen_random_uuid(), $1, $2, 'pageview', $3, 'desktop', NOW(), false)`,
				siteID, sess, path); err != nil {
				t.Fatalf("seed event: %v", err)
			}
		}
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, siteID) })
}
