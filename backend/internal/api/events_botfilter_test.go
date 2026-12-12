package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/botfilter"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/ingestdrops"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// Under the bot filter (Cerberus v2 ingest switch) every request rule's drop is answered exactly like a
// stored event: 202, the keys c, id and status, status "queued". A filtered request is not stored and
// is counted under its rule; a site with bot filtering off is never judged. The same response
// invariance TestIngestResponseIsVerdictInvariant holds for the previous engine. The site's count
// (site_ingest_drops, bot_<rule>) is of page views: a filtered custom event moves the metric only.
func TestIngestUnderTheBotFilterIsVerdictInvariant(t *testing.T) {
	gin.SetMode(gin.TestMode)
	lists, err := botfilter.LoadLists("")
	if err != nil {
		t.Fatal(err)
	}
	const geometry = `"screen":{"width":1440,"height":900},"timezone":"Europe/Brussels","language":"en-US"`
	const browser = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	cases := []struct {
		name, body, ua, ip string
		filterBots         bool
		rule               botfilter.Rule
	}{
		{"a clean request is stored", `{"domain":"example.com","url":"https://example.com/p",` + geometry + `}`, browser, "81.82.83.84", true, botfilter.None},
		{"a declared crawler", `{"domain":"example.com","url":"https://example.com/p",` + geometry + `}`, "Googlebot/2.1 (+http://www.google.com/bot.html)", "81.82.83.84", true, botfilter.KnownBot},
		{"a referrer on the spam list", `{"domain":"example.com","url":"https://example.com/p","referrer":"https://01casino-x.ru/x",` + geometry + `}`, browser, "81.82.83.84", true, botfilter.KnownBot},
		// * Cypress, not HeadlessChrome: the crawler list already names HeadlessChrome, and known_bot is checked first.
		{"a browser that declares automation", `{"domain":"example.com","url":"https://example.com/p",` + geometry + `}`, browser + " Cypress/13.6.0", "81.82.83.84", true, botfilter.Automation},
		{"a hosting network", `{"domain":"example.com","url":"https://example.com/p",` + geometry + `}`, browser, "3.0.0.1", true, botfilter.Datacenter},
		{"an impossible window", `{"domain":"example.com","url":"https://example.com/p","screen":{"width":5,"height":5},"timezone":"Europe/Brussels","language":"en-US"}`, browser, "81.82.83.84", true, botfilter.ImpossibleDevice},
		{"a crawler's custom event: refused, not a page view", `{"domain":"example.com","url":"https://example.com/p","name":"signup",` + geometry + `}`, "Googlebot/2.1 (+http://www.google.com/bot.html)", "81.82.83.84", true, botfilter.KnownBot},
		{"bot filtering off: never judged", `{"domain":"example.com","url":"https://example.com/p",` + geometry + `}`, "Googlebot/2.1 (+http://www.google.com/bot.html)", "3.0.0.1", false, botfilter.None},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stored := false
			site := &database.Site{ID: "site-1", Domain: "example.com", UserID: "u1", CollectPagePaths: true, CollectReferrers: true,
				CollectDeviceInfo: true, CollectGeoData: "none", CollectScreenResolution: true, FilterBots: tc.filterBots}
			db := &mockEventStore{
				getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) { return site, nil },
				createEvent: func(ctx context.Context, event *database.Event) error {
					stored = true
					return nil
				},
			}
			drops := &ingestFenceDropSpy{}
			recorder := ingestdrops.New(drops, time.Hour)
			r := gin.New()
			r.Use(func(c *gin.Context) { c.Set("clientIP", tc.ip); c.Next() })
			r.POST("/events", CreateEventHandler(db, nil, nil, nil, nil, recorder, nil, nil, WithBotFilter(lists)))

			var before float64
			if tc.rule != botfilter.None {
				before = testutil.ToFloat64(metrics.BotfilterFiltered.WithLabelValues("ingest", string(tc.rule)))
			}
			req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", "https://example.com")
			req.Header.Set("User-Agent", tc.ua)
			req.Header.Set("X-Country", "BE")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			var resp map[string]interface{}
			if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
				t.Fatalf("decode: %v (body %q)", err, w.Body.String())
			}
			keys := make([]string, 0, len(resp))
			for k := range resp {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			if w.Code != http.StatusAccepted || strings.Join(keys, ",") != "c,id,status" || resp["status"] != "queued" || resp["id"] == "" {
				t.Fatalf("answer %d %v, want 202 with exactly c,id,status and status queued", w.Code, resp)
			}
			if want := tc.rule == botfilter.None; stored != want {
				t.Fatalf("stored %v, want %v", stored, want)
			}
			if tc.rule != botfilter.None {
				if after := testutil.ToFloat64(metrics.BotfilterFiltered.WithLabelValues("ingest", string(tc.rule))); after != before+1 {
					t.Fatalf("pulse_botfilter_filtered_total{rule=%q} moved %v, want 1", tc.rule, after-before)
				}
			}
			recorder.Flush(context.Background())
			var want []string
			if tc.rule != botfilter.None && !strings.Contains(tc.body, `"name":`) {
				want = []string{"site-1/bot_" + string(tc.rule)}
			}
			if got := drops.take(); strings.Join(got, ",") != strings.Join(want, ",") {
				t.Fatalf("site_ingest_drops: got %v, want %v", got, want)
			}
		})
	}
}

// A request the bot filter refuses is neither looked up nor counted in pulse_geo_lookups_total
// (30-11-2026): a known crawler's burst, nearly all resolving to a country only, read as a failing
// GeoIP database and raised PulseGeoIPResolutionDegraded. Its refusal is still counted, in the
// fleet counter, the per-site count and the filter's own metric. The clean visitor is the control:
// on the same site it moves the GeoIP count by one, so a count that stays put means what it says.
// A country-only site does no GeoIP lookup (the country is the CDN's header) and counts nothing.
func TestGeoLookupsCountOnlyTheLookupsOfStoredFullGeoEvents(t *testing.T) {
	gin.SetMode(gin.TestMode)
	lists, err := botfilter.LoadLists("")
	if err != nil {
		t.Fatal(err)
	}
	const body = `{"domain":"example.com","url":"https://example.com/p","screen":{"width":1440,"height":900},"timezone":"Europe/Brussels","language":"en-US"}`
	const browser = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	const crawler = "Googlebot/2.1 (+http://www.google.com/bot.html)"
	geoLookups := func() float64 {
		var n float64
		for _, result := range []string{"full", "country_only", "empty"} {
			n += testutil.ToFloat64(metrics.GeoLookups.WithLabelValues(result))
		}
		return n
	}
	cases := []struct {
		name, ua, geoSetting string
		rule                 botfilter.Rule
		wantStored           bool
		wantGeoLookups       float64
	}{
		{"a clean visitor on a full-geo site is looked up and counted once", browser, "full", botfilter.None, true, 1},
		{"a refused crawler on a full-geo site is neither looked up nor counted", crawler, "full", botfilter.KnownBot, false, 0},
		{"a country-only site does no GeoIP lookup and counts nothing", browser, "country", botfilter.None, true, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stored *database.Event
			site := &database.Site{ID: "site-1", Domain: "example.com", UserID: "u1", CollectPagePaths: true, CollectReferrers: true,
				CollectDeviceInfo: true, CollectGeoData: tc.geoSetting, CollectScreenResolution: true, FilterBots: true}
			db := &mockEventStore{
				getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) { return site, nil },
				createEvent: func(ctx context.Context, event *database.Event) error {
					stored = event
					return nil
				},
			}
			drops := &ingestFenceDropSpy{}
			recorder := ingestdrops.New(drops, time.Hour)
			r := gin.New()
			r.Use(func(c *gin.Context) { c.Set("clientIP", "81.82.83.84"); c.Next() })
			r.POST("/events", CreateEventHandler(db, nil, nil, nil, nil, recorder, nil, nil, WithBotFilter(lists)))

			geoBefore := geoLookups()
			var filteredBefore, droppedBefore float64
			if tc.rule != botfilter.None {
				filteredBefore = testutil.ToFloat64(metrics.BotfilterFiltered.WithLabelValues("ingest", string(tc.rule)))
				droppedBefore = testutil.ToFloat64(metrics.IngestDropped.WithLabelValues("bot_" + string(tc.rule)))
			}
			req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", "https://example.com")
			req.Header.Set("User-Agent", tc.ua)
			req.Header.Set("X-Country", "BE")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			if w.Code != http.StatusAccepted {
				t.Fatalf("answer %d, want 202", w.Code)
			}
			if (stored != nil) != tc.wantStored {
				t.Fatalf("stored %v, want %v", stored != nil, tc.wantStored)
			}
			if got := geoLookups() - geoBefore; got != tc.wantGeoLookups {
				t.Fatalf("pulse_geo_lookups_total moved %v, want %v", got, tc.wantGeoLookups)
			}
			if tc.wantStored && (stored.Country == nil || *stored.Country != "BE") {
				t.Fatalf("stored country %v, want BE (the CDN's header)", stored.Country)
			}
			if tc.rule != botfilter.None {
				if got := testutil.ToFloat64(metrics.BotfilterFiltered.WithLabelValues("ingest", string(tc.rule))) - filteredBefore; got != 1 {
					t.Fatalf("pulse_botfilter_filtered_total{rule=%q} moved %v, want 1", tc.rule, got)
				}
				if got := testutil.ToFloat64(metrics.IngestDropped.WithLabelValues("bot_"+string(tc.rule))) - droppedBefore; got != 1 {
					t.Fatalf("pulse_ingest_dropped_total{reason=%q} moved %v, want 1", "bot_"+string(tc.rule), got)
				}
				recorder.Flush(context.Background())
				if got := drops.take(); strings.Join(got, ",") != "site-1/bot_"+string(tc.rule) {
					t.Fatalf("site_ingest_drops: got %v, want the refused page view", got)
				}
			}
		})
	}
}
