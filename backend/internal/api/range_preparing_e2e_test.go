package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/analytics/daystatebuilder"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestLongRangeStillBeingPreparedAnswers503ThenServes is the case measured on a Community Edition server on 10-12-2026,
// on Postgres and ClickHouse: a site whose first events are three days old, read over 12 months before the day-state
// builder has built its days. After the ingest cut, through the dashboard route's direct day-state branch (the
// Community Edition's shape: no shared-build store) and its shared branch (Cloud's), and through a card route (the read
// router's refusal):
//
//  1. a builder schedule whose horizon does not reach the missing days: the 422, as before;
//  2. production's schedule, no day built: 503, Retry-After 15, never stored, code range_preparing;
//  3. the days built (wmBuildState, what the builder leaves behind): 200, from per-day state.
//
// It needs Postgres and ClickHouse, so it runs in cdc-test.yml's chdash-equivalence step.
//
// MUTATION CHECKS: the dashboard's direct branch not setting perCardCause (stats.go) answers that branch 422 in step
// 2; sharedBuildOrDirect returning the bare errSharedBuildOverRange answers the shared branch and the card 422.
func TestLongRangeStillBeingPreparedAnswers503ThenServes(t *testing.T) {
	wmResetEngines(t)
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	now := time.Now().In(wmLoc)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, wmLoc)
	first := today.AddDate(0, 0, -3)

	wmPartitionsFrom(t, db, first)
	orgID, site := wmSite(t, db)
	wmSeedEvents(t, db, site.ID, []wmEvent{
		{session: "prep-first", visitor: "v-prep-1", path: "/prep-first", country: "BE", at: first.Add(10 * time.Hour), engaged: wmF(12)},
		{session: "prep-recent", visitor: "v-prep-2", path: "/prep-recent", country: "FR", at: today.AddDate(0, 0, -1).Add(15 * time.Hour), engaged: wmF(20)},
	})
	ch, cc := wmClickHouse(t, db, site.ID)
	setIngestCut(t, true)
	query := "?start_date=" + today.AddDate(0, 0, -364).Format("2006-01-02") + "&end_date=" + today.Format("2006-01-02") + "&interval=day&limit=10"

	type route struct {
		name, path string
		handler    func() gin.HandlerFunc
	}
	routes := []route{
		{"dashboard", "/sites/:id/dashboard", func() gin.HandlerFunc {
			dashboardCache, _, _ := newWarmerDeps(t) // a fresh Redis per request: no cached answer
			return GetDashboardHandler(db, dashboardCache)
		}},
		{"stats card", "/sites/:id/stats", func() gin.HandlerFunc { return GetStatsHandler(db) }},
	}
	get := func(t *testing.T, rt route) *httptest.ResponseRecorder {
		t.Helper()
		r := gin.New()
		r.Use(setOrg(orgID))
		r.GET(rt.path, ReadReplicaMiddleware(db), CacheControlMiddleware(), rt.handler())
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, strings.Replace(rt.path, ":id", site.ID, 1)+query, nil))
		return w
	}
	each := func(t *testing.T, check func(t *testing.T, w *httptest.ResponseRecorder)) {
		t.Helper()
		for _, mode := range []string{"direct", "shared"} {
			wmEngines(t, cc, mode)
			prepInstallRouter(t, cc)
			for _, rt := range routes {
				t.Run(mode+"/"+rt.name, func(t *testing.T) { check(t, get(t, rt)) })
			}
		}
	}

	// 1. The missing days (today-3, today-2) are outside a horizon of one closed day: no wait fixes it.
	withBuilderSchedule(t, &daystatebuilder.Schedule{OpenDayEnabled: true, RecentClosedDays: 0, BackfillDays: 1})
	t.Run("outside the builder's schedule", func(t *testing.T) {
		each(t, func(t *testing.T, w *httptest.ResponseRecorder) {
			if w.Code != http.StatusUnprocessableEntity || w.Header().Get("Retry-After") != "" || strings.Contains(w.Body.String(), "range_preparing") {
				t.Fatalf("%d (Retry-After %q) %s; want the 422", w.Code, w.Header().Get("Retry-After"), w.Body.String())
			}
		})
	})

	// 2. Production's schedule: every missing day is one the builder builds.
	withBuilderSchedule(t, &daystatebuilder.Schedule{OpenDayEnabled: true, RecentClosedDays: 5, BackfillDays: 400})
	t.Run("days the builder has still to build", func(t *testing.T) {
		each(t, func(t *testing.T, w *httptest.ResponseRecorder) {
			if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "15" || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("%d (Retry-After %q, Cache-Control %q) %s; want 503, 15, no-store",
					w.Code, w.Header().Get("Retry-After"), w.Header().Get("Cache-Control"), w.Body.String())
			}
			var body map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || len(body) != 2 ||
				body["code"] != "range_preparing" || body["error"] != "This range is still being prepared. Try again in a moment." {
				t.Fatalf("body %s; want exactly the range_preparing answer", w.Body.String())
			}
		})
	})

	// 3. The builder's work done: the same request is answered, from per-day state.
	wmBuildState(t, ch, site.ID, first, today)
	t.Run("days built", func(t *testing.T) {
		each(t, func(t *testing.T, w *httptest.ResponseRecorder) {
			if w.Code != http.StatusOK {
				t.Fatalf("%d %s; want 200", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), `"pageviews":2`) {
				t.Fatalf("%s; want both pageviews counted", w.Body.String())
			}
		})
	})
}

// prepInstallRouter installs the read router as the cut boots it (cutInstallRouter), with the stats card's surface on too.
func prepInstallRouter(t *testing.T, cc *chdash.Client) {
	t.Helper()
	cutInstallRouter(t, cc)
	rc := chread.NewClient(chread.Config{
		Client: cc,
		Surfaces: map[string]config.CHReadMode{
			database.CHRealtimeSurface:     config.CHReadOn,
			database.CHDataWindowSurface:   config.CHReadOn,
			database.CHJourneysReadSurface: config.CHReadOn,
			CHStatsSurface:                 config.CHReadOn,
		},
	})
	database.SetCHReadModeResolver(rc)
	SetCHReadRouterClient(rc)
}
