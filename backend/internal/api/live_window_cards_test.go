package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// These tests pin PULSE-192: in realtime mode the dashboard's KPI rail and chart read
// /dashboard?minutes=5, but a card whose list overflows one page fetches its full list
// from a per-card endpoint, and Outbound reads the goal-property endpoints. Those
// accepted only dates, so the frontend sent the CALENDAR DAY the live window falls in,
// and a card showed the whole day under a five-minute KPI rail (a customer saw 510
// visitors in the rail and one referrer with 9,640 below it, 01-10-2026).
//
// Every card endpoint now answers ?minutes=N through dashboardRange, with exactly the
// dashboard fan-out's rules and bounds. Each case below plants one event two minutes old
// and one thirty minutes old, with different values in every dimension, and asserts the
// live answer holds the fresh one and not the stale one, through real SQL.
//
// MUTATION CHECK: make dashboardRange skip parseLiveWindow (call memberRange directly)
// and every case goes red: the request carries no dates, so memberRange answers its
// default range and the thirty-minute-old event reappears.

type liveCardEvent struct {
	age       time.Duration
	eventName string
	path      string
	referrer  string
	country   string
	city      string
	region    string
	device    string
	screen    string
	browser   string
	os        string
	language  string
	timezone  string
	utm       string
	outbound  string
}

func TestDashboardCardEndpointsAnswerTheLiveWindow(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)

	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)

	insert := func(e liveCardEvent) {
		t.Helper()
		var props any
		if e.outbound != "" {
			b, _ := json.Marshal(map[string]string{"url": e.outbound, "page_path": e.path})
			props = string(b)
		}
		_, err := db.DB().Exec(`
			INSERT INTO events (id, site_id, session_id, event_name, path, referrer, country, city, region,
			                    device_type, screen_resolution, browser, os, language, timezone,
			                    utm_source, utm_medium, utm_campaign, properties, timestamp)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $16, $16, $17::jsonb, $18)`,
			uuid.New().String(), site.ID, strings.ReplaceAll(uuid.New().String(), "-", ""), e.eventName, e.path,
			e.referrer, e.country, e.city, e.region, e.device, e.screen, e.browser, e.os, e.language, e.timezone,
			e.utm, props, time.Now().Add(-e.age))
		if err != nil {
			t.Fatalf("insert %s event: %v", e.eventName, err)
		}
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })

	fresh := liveCardEvent{2 * time.Minute, "pageview", "/fresh-page", "fresh-ref.example", "NL", "Freshcity", "Freshregion",
		"desktop", "1111x111", "Freshbrowser", "FreshOS", "nl-NL", "Europe/Amsterdam", "freshutm", ""}
	stale := liveCardEvent{30 * time.Minute, "pageview", "/stale-page", "stale-ref.example", "BR", "Stalecity", "Staleregion",
		"mobile", "2222x222", "Stalebrowser", "StaleOS", "pt-BR", "America/Sao_Paulo", "staleutm", ""}
	insert(fresh)
	insert(stale)
	freshOut, staleOut := fresh, stale
	freshOut.eventName, freshOut.outbound = "outbound_link", "https://fresh-out.example/x"
	staleOut.eventName, staleOut.outbound = "outbound_link", "https://stale-out.example/x"
	insert(freshOut)
	insert(staleOut)

	staleMarkers := []string{"/stale-page", "stale-ref.example", `"BR"`, "Stalecity", "Staleregion", "2222x222",
		"Stalebrowser", "StaleOS", "pt-BR", "Sao_Paulo", "staleutm", "stale-out.example", `"mobile"`}

	router := gin.New()
	router.Use(setOrg(org))
	router.GET("/sites/:id/pages", GetTopPagesHandler(db))
	router.GET("/sites/:id/referrers", GetTopReferrersHandler(db))
	router.GET("/sites/:id/channels", GetChannelsHandler(db))
	router.GET("/sites/:id/countries", GetCountriesHandler(db))
	router.GET("/sites/:id/cities", GetCitiesHandler(db))
	router.GET("/sites/:id/regions", GetRegionsHandler(db))
	router.GET("/sites/:id/languages", GetLanguagesHandler(db))
	router.GET("/sites/:id/timezones", GetTimezonesHandler(db))
	router.GET("/sites/:id/browsers", GetBrowsersHandler(db))
	router.GET("/sites/:id/os", GetOSHandler(db))
	router.GET("/sites/:id/devices", GetDevicesHandler(db))
	router.GET("/sites/:id/screen-resolutions", GetScreenResolutionsHandler(db))
	router.GET("/sites/:id/entry-pages", GetEntryPagesHandler(db))
	router.GET("/sites/:id/exit-pages", GetExitPagesHandler(db))
	router.GET("/sites/:id/campaigns", GetCampaignsHandler(db))
	router.GET("/sites/:id/goals/stats", GetGoalStatsHandler(db))
	router.GET("/sites/:id/goals/:eventName/properties", GetEventPropertyKeysHandler(db))
	router.GET("/sites/:id/goals/:eventName/properties/:propName", GetEventPropertyValuesHandler(db))

	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/sites/%s%s", site.ID, path), nil))
		return w
	}

	for _, tc := range []struct {
		path  string
		fresh string // a value only the fresh event carries; "" = the endpoint shows no such value
	}{
		{"/pages?minutes=5&limit=100", "/fresh-page"},
		{"/referrers?minutes=5&limit=100", "fresh-ref.example"},
		{"/channels?minutes=5", ""},
		{"/countries?minutes=5&limit=250", `"NL"`},
		{"/cities?minutes=5&limit=250", "Freshcity"},
		{"/regions?minutes=5&limit=250", "Freshregion"},
		{"/languages?minutes=5&limit=250", "nl-NL"},
		{"/languages?minutes=5&limit=250&group=language", ""},
		{"/timezones?minutes=5&limit=250", "Europe/Amsterdam"},
		{"/browsers?minutes=5&limit=100", "Freshbrowser"},
		{"/os?minutes=5&limit=100", "FreshOS"},
		{"/devices?minutes=5&limit=100", "desktop"},
		{"/screen-resolutions?minutes=5&limit=100", "1111x111"},
		{"/entry-pages?minutes=5&limit=100", "/fresh-page"},
		{"/exit-pages?minutes=5&limit=100", "/fresh-page"},
		{"/campaigns?minutes=5&limit=10", "freshutm"},
		{"/goals/stats?minutes=5", "outbound_link"},
		{"/goals/outbound_link/properties?minutes=5", "url"},
		{"/goals/outbound_link/properties/url?minutes=5&limit=1000", "fresh-out.example"},
		{"/goals/outbound_link/properties/page_path?minutes=5&limit=1000", "/fresh-page"},
	} {
		w := get(tc.path)
		if w.Code != http.StatusOK {
			t.Errorf("%s: got %d, body %s", tc.path, w.Code, w.Body.String())
			continue
		}
		body := w.Body.String()
		for _, m := range staleMarkers {
			if strings.Contains(body, m) {
				t.Errorf("%s: the live answer holds %s from the event 30 minutes old (the window was not applied); body %s", tc.path, m, body)
			}
		}
		if tc.fresh != "" && !strings.Contains(body, tc.fresh) {
			t.Errorf("%s: the live answer lacks %s from the event 2 minutes old; body %s", tc.path, tc.fresh, body)
		}
	}

	// The control: the same endpoints over a span holding both events DO carry the stale
	// values, so a pass above is the window at work and not an endpoint that ignores the
	// planted rows.
	for _, path := range []string{"/countries?minutes=60&limit=250", "/referrers?minutes=60&limit=100", "/goals/outbound_link/properties/url?minutes=60&limit=1000"} {
		w := get(path)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "BR") && !strings.Contains(w.Body.String(), "stale-") {
			t.Errorf("control %s: expected the 30-minute-old event inside a 60-minute window; got %d %s", path, w.Code, w.Body.String())
		}
	}

	// The dashboard fan-out's rules, unchanged: never combined with dates or a period, and
	// bounded 5..1440.
	for _, path := range []string{
		"/countries?minutes=5&period=today",
		"/countries?minutes=5&start_date=2026-10-01&end_date=2026-10-01",
		"/referrers?minutes=4",
		"/pages?minutes=1441",
		"/goals/outbound_link/properties/url?minutes=abc",
	} {
		if w := get(path); w.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400; body %s", path, w.Code, w.Body.String())
		}
	}
}
