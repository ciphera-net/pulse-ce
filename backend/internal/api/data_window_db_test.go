package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/cache"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func seedWindowEvents(t *testing.T, db *database.Client, siteID string, ats ...time.Time) {
	t.Helper()
	for _, at := range ats {
		if _, err := db.DB().Exec(`
			INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp, excluded)
			VALUES ($1, $2, $3, 'pageview', '/', 'desktop', $4, false)`,
			uuid.New().String(), siteID, uuid.New().String()[:32], at); err != nil {
			t.Fatalf("insert event: %v", err)
		}
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, siteID) })
}

func ensurePartitionsBack(t *testing.T, db *database.Client, monthsBack int) {
	t.Helper()
	for m := -monthsBack; m <= 1; m++ {
		if _, err := db.DB().Exec(`SELECT create_monthly_partition($1)`, m); err != nil {
			t.Fatalf("create events partition (months_ahead=%d): %v", m, err)
		}
	}
}

// TestDataWindowEndpoint: members get every surface (null where empty), another tenant
// gets 403, and the second read comes from the Redis cache.
//
// MUTATION CHECKS: swap verifySiteOwnership for verifySiteAccess and the cross-tenant
// case on a public site goes red (and TestOnlyShareHandlersUseVerifySiteAccess); drop
// the cache Set and the cached-read assertion goes red.
func TestDataWindowEndpoint(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ensurePartitionsBack(t, db, 2)
	gin.SetMode(gin.TestMode)

	orgA := dbtesting.SeedOrg(t, db)
	orgB := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgA)
	if _, err := db.DB().Exec(`UPDATE sites SET timezone = 'Europe/Brussels', is_public = true WHERE id = $1`, site.ID); err != nil {
		t.Fatalf("site setup: %v", err)
	}
	dbtesting.SetSiteRetention(t, db, site.ID, 24)
	first := time.Now().AddDate(0, 0, -20)
	seedWindowEvents(t, db, site.ID, first)

	mr := miniredis.RunT(t)
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rc.Close()
	SetDataWindowCache(cache.NewDashboardCache(rc))
	t.Cleanup(func() { SetDataWindowCache(nil) })

	get := func(org string) *httptest.ResponseRecorder {
		r := gin.New()
		r.Use(setOrg(org))
		r.GET("/sites/:id/data-window", GetSiteDataWindowHandler(db))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+site.ID+"/data-window", nil))
		return w
	}

	w := get(orgA)
	if w.Code != http.StatusOK {
		t.Fatalf("member: %d %s", w.Code, w.Body.String())
	}
	var body struct {
		Surfaces map[string]*database.DayWindow `json:"surfaces"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	brussels, _ := time.LoadLocation("Europe/Brussels")
	if d := body.Surfaces["dashboard"]; d == nil || d.From != first.In(brussels).Format("2006-01-02") {
		t.Errorf("dashboard window = %+v, want from %s", d, first.In(brussels).Format("2006-01-02"))
	}
	for _, s := range database.AllSurfaces {
		if _, ok := body.Surfaces[string(s)]; !ok {
			t.Errorf("surface %q missing from the response (it must be present, null when empty)", s)
		}
	}
	if body.Surfaces["search"] != nil {
		t.Errorf("search has no data but reported %+v", body.Surfaces["search"])
	}

	// A public site is still NOT readable here by another tenant: a site's history span
	// is member information, and the share page greys by its own allowlist.
	if w := get(orgB); w.Code != http.StatusForbidden {
		t.Errorf("cross-tenant on a public site: %d, want 403", w.Code)
	}

	// Cached: an event older than the floor, inserted now, does not move the window until
	// the entry expires.
	seedWindowEvents(t, db, site.ID, time.Now().AddDate(0, 0, -30))
	w = get(orgA)
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if d := body.Surfaces["dashboard"]; d == nil || d.From != first.In(brussels).Format("2006-01-02") {
		t.Errorf("second read = %+v, want the cached window", d)
	}
}

// TestDashboardAllTimeOverMoreThanAYear is the proof All time does not 400 once a site
// holds more than a year (30-03-2027 on the sites keeping 24–36 months): a real
// dashboard request on a seeded ~420-day history answers 200, in weekly buckets the
// SERVER picked, from the first day of data.
//
// MUTATION CHECK: delete the IntervalForSpan upgrade in GetDashboardHandler and this
// request answers 400 ("interval=day supports a maximum range of 366 days").
func TestDashboardAllTimeOverMoreThanAYear(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ensurePartitionsBack(t, db, 15)
	gin.SetMode(gin.TestMode)

	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	if _, err := db.DB().Exec(`UPDATE sites SET timezone = 'UTC' WHERE id = $1`, site.ID); err != nil {
		t.Fatalf("site setup: %v", err)
	}
	dbtesting.SetSiteRetention(t, db, site.ID, 24) // * the 420 days below stay inside it
	first := time.Now().UTC().AddDate(0, 0, -420)
	seedWindowEvents(t, db, site.ID, first, time.Now().UTC().AddDate(0, 0, -1))

	mr := miniredis.RunT(t)
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rc.Close()
	dc := cache.NewDashboardCache(rc)

	r := gin.New()
	r.Use(setOrg(org))
	r.GET("/sites/:id/dashboard", GetDashboardHandler(db, dc))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/sites/%s/dashboard?period=all&interval=day&limit=10", site.ID), nil))
	if w.Code != http.StatusOK {
		t.Fatalf("All time over ~420 days: %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		DateRange  DateRange `json:"date_range"`
		Interval   string    `json:"interval"`
		DailyStats []struct {
			Date      time.Time `json:"date"`
			Pageviews int       `json:"pageviews"`
		} `json:"daily_stats"`
		Stats struct {
			Pageviews int `json:"pageviews"`
		} `json:"stats"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Interval != "week" {
		t.Errorf("interval = %q, want the server-picked week", resp.Interval)
	}
	if resp.DateRange.Start != first.Format("2006-01-02") {
		t.Errorf("date_range.start = %s, want the first day of data %s", resp.DateRange.Start, first.Format("2006-01-02"))
	}
	if n := len(resp.DailyStats); n < 60 || n > 62 {
		t.Errorf("%d buckets, want ~61 weekly buckets over 420 days", n)
	}
	sum := 0
	for _, b := range resp.DailyStats {
		sum += b.Pageviews
		if b.Date.Weekday() != time.Monday {
			t.Errorf("bucket %s is not a Monday", b.Date)
			break
		}
	}
	if sum != 2 || resp.Stats.Pageviews != 2 {
		t.Errorf("pageviews: buckets %d, headline %d — want both 2", sum, resp.Stats.Pageviews)
	}
}
