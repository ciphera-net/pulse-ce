package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/ingestnorm"
)

// * The device / browser / OS triple ingest stores lives in ingestnorm (ParseClient), and this package
// * keeps unexported aliases of its parsers for events.go. These tests pin that the aliases, the leaf's
// * ParseClient and the event the handler really stores are ONE answer for real browsers, the iPad
// * client_os_hint path included. The table is internal/ingestnorm's client_test.go table: change a
// * row in both or in neither (that file says where the expectations were captured).

// ingestClientTripleCase is one row: what the tracker sends (User-Agent header, viewport, client_os_hint)
// and the triple that is stored.
type ingestClientTripleCase struct {
	name    string
	ua      string
	w, h    int
	hint    string
	device  string
	browser string
	os      string
}

// ingestClientTripleIPadUA is the one User-Agent iPadOS 13+ shares with macOS desktop Safari.
const ingestClientTripleIPadUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.5 Safari/605.1.15"

var ingestClientTripleCases = []ingestClientTripleCase{
	{"iPhone Safari", "Mozilla/5.0 (iPhone; CPU iPhone OS 17_5 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.5 Mobile/15E148 Safari/604.1", 390, 844, "", "mobile", "Safari", "iOS"},
	{"Android Chrome", "Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Mobile Safari/537.36", 412, 915, "", "mobile", "Chrome", "Android"},
	{"Samsung Internet", "Mozilla/5.0 (Linux; Android 14; SAMSUNG SM-S921B) AppleWebKit/537.36 (KHTML, like Gecko) SamsungBrowser/25.0 Chrome/121.0.0.0 Mobile Safari/537.36", 384, 824, "", "mobile", "Samsung Internet", "Android"},
	{"Chrome on Windows", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36", 1920, 1080, "", "desktop", "Chrome", "Windows"},
	{"Chrome on macOS", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36", 1728, 1117, "", "desktop", "Chrome", "macOS"},
	{"Safari on macOS", ingestClientTripleIPadUA, 1512, 982, "", "desktop", "Safari", "macOS"},
	{"Firefox on Windows", "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:128.0) Gecko/20100101 Firefox/128.0", 1920, 1080, "", "desktop", "Firefox", "Windows"},
	{"Edge on Windows", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36 Edg/126.0.0.0", 1536, 864, "", "desktop", "Edge", "Windows"},
	{"Instagram in-app browser on iPhone", "Mozilla/5.0 (iPhone; CPU iPhone OS 17_5 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 Instagram 330.0.0.0.0 (iPhone14,2; iOS 17_5; en_US)", 390, 844, "", "mobile", "Instagram Browser", "iOS"},
	{"iPad Pro 12.9 Safari, iPadOS hint", ingestClientTripleIPadUA, 1024, 1366, "iPadOS", "tablet", "Safari", "iOS"},
	{"iPad mini Safari, iPadOS hint", ingestClientTripleIPadUA, 744, 1133, "iPadOS", "tablet", "Safari", "iOS"},
	{"iPad Pro 12.9 Safari, no hint", ingestClientTripleIPadUA, 1024, 1366, "", "desktop", "Safari", "macOS"},
	{"iPad Air Safari, no hint", ingestClientTripleIPadUA, 820, 1180, "", "tablet", "Safari", "macOS"},
	{"iPad Safari, untrusted hint", ingestClientTripleIPadUA, 1024, 1366, "Windows", "desktop", "Safari", "macOS"},
}

// ingestClientTripleText renders a nullable stored column for a failure message.
func ingestClientTripleText(p *string) string {
	if p == nil {
		return "NULL"
	}
	return strconv.Quote(*p)
}

// * ParseClient and the handler's own aliases give each row's golden triple. The alias triple is built
// * the way the handler builds it (events.go: the hinted device type, the browser, the hinted OS), so
// * an alias that points at the wrong leaf function fails here, not in production.
func TestIngestClientTripleGoldenMatchesTheHandlersAliases(t *testing.T) {
	for _, c := range ingestClientTripleCases {
		t.Run(c.name, func(t *testing.T) {
			device, browser, os := ingestnorm.ParseClient(c.ua, c.w, c.h, c.hint)
			if device != c.device || browser != c.browser || os != c.os {
				t.Errorf("ingestnorm.ParseClient(%q, %d, %d, %q) = (%q, %q, %q), want (%q, %q, %q)",
					c.ua, c.w, c.h, c.hint, device, browser, os, c.device, c.browser, c.os)
			}
			aliasDevice := parseDeviceTypeWithHint(c.ua, c.w, c.h, c.hint)
			aliasBrowser := parseBrowser(c.ua)
			aliasOS := parseOSWithHint(c.ua, c.hint)
			if aliasDevice != device || aliasBrowser != browser || aliasOS != os {
				t.Errorf("the handler's parsers give (%q, %q, %q) but ParseClient gives (%q, %q, %q) for %q (%d x %d, hint %q)",
					aliasDevice, aliasBrowser, aliasOS, device, browser, os, c.ua, c.w, c.h, c.hint)
			}
			// * The three unhinted aliases are the same functions the hinted ones fall through to.
			if c.hint == "" {
				if got := parseDeviceType(c.ua, c.w, c.h); got != device {
					t.Errorf("parseDeviceType(%q, %d, %d) = %q, want %q", c.ua, c.w, c.h, got, device)
				}
				if got := parseOS(c.ua); got != os {
					t.Errorf("parseOS(%q) = %q, want %q", c.ua, got, os)
				}
			}
		})
	}
}

// * What CreateEventHandler STORES for each row is that triple: a site that collects device info keeps
// * the device type, and the browser and OS as NULL when no rule recognised them; a site that does not
// * keeps none of the three. This is the handler end to end (the mock store sees the event the buffer
// * would persist), so a handler that stopped honouring the iPadOS hint fails the iPad rows here.
//
// MUTATION CHECK: in events.go change `os = parseOSWithHint(userAgent, req.ClientOSHint)` (the stored
// OS, in the CollectDeviceInfo block) to `os = parseOS(userAgent)` and the two iPadOS-hint rows fail.
func TestCreateEventHandler_StoresTheClientTriple(t *testing.T) {
	gin.SetMode(gin.TestMode)
	SetSessionSecret("test-master-secret-abcdefghij")

	for _, collect := range []bool{true, false} {
		site := &database.Site{
			ID: "site-1", Domain: "example.com", UserID: "u1",
			CollectPagePaths: true, CollectGeoData: "none", CollectDeviceInfo: collect,
		}
		var stored []*database.Event
		db := &mockEventStore{
			getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) { return site, nil },
			createEvent:     func(ctx context.Context, event *database.Event) error { stored = append(stored, event); return nil },
		}
		router := gin.New()
		router.Use(StoreClientIPMiddleware())
		router.POST("/events", CreateEventHandler(db, nil, nil, nil, nil, nil, nil, nil))

		for _, c := range ingestClientTripleCases {
			stored = nil
			body := map[string]any{
				"domain": "example.com",
				"url":    "https://example.com/",
				"screen": map[string]int{"width": c.w, "height": c.h},
			}
			if c.hint != "" {
				body["client_os_hint"] = c.hint
			}
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(string(raw)))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", "https://example.com")
			req.Header.Set("User-Agent", c.ua)
			req.Header.Set("X-Forwarded-For", "203.0.113.7")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != http.StatusAccepted {
				t.Fatalf("%s (collect_device_info=%v): ingest returned %d: %s", c.name, collect, w.Code, w.Body.String())
			}
			if len(stored) != 1 {
				t.Fatalf("%s (collect_device_info=%v): stored %d events, want 1", c.name, collect, len(stored))
			}
			e := stored[0]
			if !collect {
				if e.DeviceType != "" || e.Browser != nil || e.OS != nil {
					t.Errorf("%s: a site that does not collect device info stored (%q, %s, %s), want (\"\", NULL, NULL)",
						c.name, e.DeviceType, ingestClientTripleText(e.Browser), ingestClientTripleText(e.OS))
				}
				continue
			}
			if e.DeviceType != c.device {
				t.Errorf("%s: stored device_type %q, want %q", c.name, e.DeviceType, c.device)
			}
			if derefString(e.Browser) != c.browser || (e.Browser == nil) != (c.browser == "") {
				t.Errorf("%s: stored browser %s, want %q (NULL when empty)", c.name, ingestClientTripleText(e.Browser), c.browser)
			}
			if derefString(e.OS) != c.os || (e.OS == nil) != (c.os == "") {
				t.Errorf("%s: stored os %s, want %q (NULL when empty)", c.name, ingestClientTripleText(e.OS), c.os)
			}
		}
	}
}

// * A request with no User-Agent header is stored with no browser and no OS (NULL), the device type
// * coming from the viewport alone: the handler passes "Unknown", which parses as the empty string.
func TestCreateEventHandler_NoUserAgentStoresNoBrowserOrOS(t *testing.T) {
	gin.SetMode(gin.TestMode)
	SetSessionSecret("test-master-secret-abcdefghij")
	site := &database.Site{
		ID: "site-1", Domain: "example.com", UserID: "u1",
		CollectPagePaths: true, CollectGeoData: "none", CollectDeviceInfo: true,
	}
	var stored []*database.Event
	db := &mockEventStore{
		getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) { return site, nil },
		createEvent:     func(ctx context.Context, event *database.Event) error { stored = append(stored, event); return nil },
	}
	router := gin.New()
	router.Use(StoreClientIPMiddleware())
	router.POST("/events", CreateEventHandler(db, nil, nil, nil, nil, nil, nil, nil))

	body := `{"domain":"example.com","url":"https://example.com/","screen":{"width":390,"height":844}}`
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://example.com")
	req.Header.Del("User-Agent")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("ingest returned %d: %s", w.Code, w.Body.String())
	}
	if len(stored) != 1 {
		t.Fatalf("stored %d events, want 1", len(stored))
	}
	wantDevice, _, _ := ingestnorm.ParseClient("", 390, 844, "")
	if stored[0].DeviceType != wantDevice || stored[0].Browser != nil || stored[0].OS != nil {
		t.Errorf("no User-Agent stored (%q, %s, %s), want (%q, NULL, NULL)", stored[0].DeviceType, ingestClientTripleText(stored[0].Browser), ingestClientTripleText(stored[0].OS), wantDevice)
	}
}
