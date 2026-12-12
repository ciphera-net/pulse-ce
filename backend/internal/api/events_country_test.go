package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/geoip"
)

// geoIPFixture is internal/geoip's hand-built database (documentation address ranges only): 192.0.2.0/26 is BE with a
// region and a city, 192.0.2.64/26 is DE with neither. internal/geoip/placeindex_test.go lists every network in it.
const geoIPFixture = "../geoip/testdata/fixture.mmdb"

// useGeoIPFixture opens the fixture as the package's GeoIP database for one test and closes it after. A closed
// database answers every lookup with nothing, as a server with no database does, so no later test sees it.
func useGeoIPFixture(t *testing.T) {
	t.Helper()
	geoip.Init(geoIPFixture)
	t.Cleanup(geoip.Close)
	if got := geoip.Lookup("192.0.2.65").Country; got != "DE" {
		t.Fatalf("the GeoIP fixture %s did not open: 192.0.2.65 resolves to %q, want DE", geoIPFixture, got)
	}
}

// * getCountry: the CDN's or a proxy's header first, then the GeoIP database. Pulse Cloud has Bunny's header on every
// * request; a Community Edition server has no CDN in front, so its countries come from the database.
//
// MUTATION CHECK: make getCountry return countryHeader(c) alone and the "no header" and "XX" rows fail.
func TestGetCountryCommunity_HeaderFirstThenGeoIP(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useGeoIPFixture(t)
	for _, tc := range []struct {
		name, header, value, ip, want string
	}{
		{"no header: the database's country", "", "", "192.0.2.65", "DE"},
		{"Bunny's XX (no country known): the database's", "cdn-requestcountrycode", "XX", "192.0.2.1", "BE"},
		{"Bunny's header wins over the database", "cdn-requestcountrycode", "nl", "192.0.2.65", "NL"},
		{"a proxy's X-Country wins over the database", "X-Country", "FR", "192.0.2.1", "FR"},
		{"no header, an address the database has no network for", "", "", "8.8.8.8", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
			if tc.header != "" {
				c.Request.Header.Set(tc.header, tc.value)
			}
			c.Set("clientIP", tc.ip)
			if got := getCountry(c); got != tc.want {
				t.Errorf("getCountry() = %q, want %q", got, tc.want)
			}
		})
	}
}

// * What CreateEventHandler STORES when no header names a country (a Community Edition server has no CDN in front):
// * the GeoIP database's country, in both modes that keep one, a network with no region or city below the country
// * included. A CDN's header still wins where there is one (Pulse Cloud), and a site that keeps no place stores no
// * country even where the database knows one. Before the fallback, every event a Community Edition server stored had
// * no country while its region and city came from the same database (found on a clean install, 09-12-2026).
//
// MUTATION CHECK: drop the full-mode block's `if country == "" { country = geoResult.Country }` and both "full, no
// header" rows fail; make getCountry return countryHeader(c) alone and the "country, no header" row fails.
func TestCreateEventHandler_CommunityCountryFromGeoIPWhenNoHeader(t *testing.T) {
	gin.SetMode(gin.TestMode)
	SetSessionSecret("test-master-secret-abcdefghij")
	useGeoIPFixture(t)

	for _, tc := range []struct {
		name, mode, ip, header            string
		wantCountry, wantRegion, wantCity string
	}{
		{"full, no header", "full", "192.0.2.1", "", "BE", "Test Region VOV", "Testville"},
		{"full, no header, nothing below the country", "full", "192.0.2.65", "", "DE", "", ""},
		{"full, Bunny's header", "full", "192.0.2.1", "NL", "NL", "Test Region VOV", "Testville"},
		{"country, no header", "country", "192.0.2.65", "", "DE", "", ""},
		{"country, Bunny's header", "country", "192.0.2.65", "NL", "NL", "", ""},
		{"none", "none", "192.0.2.1", "", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			site := &database.Site{
				ID: "site-1", Domain: "example.com", UserID: "u1",
				CollectPagePaths: true, CollectGeoData: tc.mode,
			}
			var stored []*database.Event
			db := &mockEventStore{
				getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) { return site, nil },
				createEvent:     func(ctx context.Context, event *database.Event) error { stored = append(stored, event); return nil },
			}
			router := gin.New()
			// * The address as either edition's client-address middleware leaves it for the handler.
			router.Use(func(c *gin.Context) { c.Set("clientIP", tc.ip); c.Next() })
			router.POST("/events", CreateEventHandler(db, nil, nil, nil, nil, nil, nil, nil))

			body := `{"domain":"example.com","url":"https://example.com/","screen":{"width":1920,"height":1080}}`
			req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", "https://example.com")
			req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36")
			if tc.header != "" {
				req.Header.Set("cdn-requestcountrycode", tc.header)
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != http.StatusAccepted {
				t.Fatalf("ingest returned %d: %s", w.Code, w.Body.String())
			}
			if len(stored) != 1 {
				t.Fatalf("stored %d events, want 1", len(stored))
			}
			e := stored[0]
			if got := derefString(e.Country); got != tc.wantCountry || (e.Country == nil) != (tc.wantCountry == "") {
				t.Errorf("stored country %s, want %q (NULL when empty)", ingestClientTripleText(e.Country), tc.wantCountry)
			}
			if got := derefString(e.Region); got != tc.wantRegion {
				t.Errorf("stored region %s, want %q", ingestClientTripleText(e.Region), tc.wantRegion)
			}
			if got := derefString(e.City); got != tc.wantCity {
				t.Errorf("stored city %s, want %q", ingestClientTripleText(e.City), tc.wantCity)
			}
		})
	}
}
