package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// * The tracking script's settings come from the site (an internal note).
// * These tests pin the resolution, the ingest drop, the settings route and its CORS, and the audit diff.

func TestScriptSettingsDefaultsMatchTheSettingsPage(t *testing.T) {
	// * The same defaults as choicesFrom in pulse-frontend's lib/tracking-script.ts: a disagreement would show one
	// * thing on the settings page and apply another on the site.
	want := ScriptSettings{
		Scroll: true, Outbound: true, Downloads: true,
		Interactions: false, Clicks: true, Copy: true, Forms: true,
		RespectDNT: true, RespectGPC: false,
	}
	if got := DefaultScriptSettings(); got != want {
		t.Fatalf("defaults = %+v, want %+v", got, want)
	}
	if got := ScriptSettingsFor(nil); got != want {
		t.Fatalf("no site = %+v, want the defaults", got)
	}
	// * The two privacy-signal keys stay in the answer, fixed for every site (ScriptSettings, 05-12-2026): a tracker
	// * before 1.13.0 sends nothing from a Do Not Track or GPC browser unless the key for its signal reads exactly
	// * false. respect_dnt true keeps those copies leaving DNT browsers out; respect_gpc false makes them count GPC
	// * browsers. Without the keys every cached or self-served copy would skip both again.
	raw, err := json.Marshal(DefaultScriptSettings())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"respect_dnt":true`) || !strings.Contains(string(raw), `"respect_gpc":false`) {
		t.Fatalf("the settings answer %s must carry respect_dnt:true and respect_gpc:false", raw)
	}
}

func TestScriptSettingsForResolvesStoredBooleansOverDefaults(t *testing.T) {
	t.Run("a site that never saved a feature takes the defaults", func(t *testing.T) {
		got := ScriptSettingsFor(&database.Site{})
		want := DefaultScriptSettings()
		if got != want {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})
	t.Run("a stored boolean wins; anything else leaves the default", func(t *testing.T) {
		site := &database.Site{ScriptFeatures: map[string]interface{}{
			"scroll":       false,
			"outbound":     false,
			"downloads":    "false", // * not a boolean: the default stands
			"interactions": true,
			"copy":         false,
			"forms":        nil,
			"sri":          true, // * legacy keys: ignored
			"frustration":  true,
			"404":          false,
		}}
		got := ScriptSettingsFor(site)
		want := ScriptSettings{
			Scroll: false, Outbound: false, Downloads: true,
			Interactions: true, Clicks: true, Copy: false, Forms: true,
			RespectDNT: true, RespectGPC: false,
		}
		if got != want {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})
}

func TestSettingDropDecisions(t *testing.T) {
	on := DefaultScriptSettings()
	with := func(edit func(*ScriptSettings)) ScriptSettings {
		s := DefaultScriptSettings()
		edit(&s)
		return s
	}
	outboundOff := with(func(s *ScriptSettings) { s.Outbound = false })
	downloadsOff := with(func(s *ScriptSettings) { s.Downloads = false })
	scrollOff := with(func(s *ScriptSettings) { s.Scroll = false })
	interactionsOn := with(func(s *ScriptSettings) { s.Interactions = true })
	copyOff := with(func(s *ScriptSettings) { s.Interactions = true; s.Copy = false })
	clicksOff := with(func(s *ScriptSettings) { s.Interactions = true; s.Clicks = false })
	formsOff := with(func(s *ScriptSettings) { s.Interactions = true; s.Forms = false })
	everythingOff := ScriptSettings{}

	cases := []struct {
		name  string
		event string
		s     ScriptSettings
		dnt   bool
		want  string
	}{
		{"a pageview on defaults is kept", "pageview", on, false, ""},
		// * Do Not Track is left out on every site, whatever its settings say (05-12-2026).
		{"Do Not Track drops a pageview", "pageview", on, true, "dnt"},
		{"Do Not Track drops the site's own custom event too", "signup", on, true, "dnt"},
		{"Do Not Track drops an outbound_link the site keeps", eventOutboundLink, on, true, "dnt"},
		{"Do Not Track drops a pageview whatever else is switched off", "pageview", everythingOff, true, "dnt"},
		{"outbound off drops outbound_link", eventOutboundLink, outboundOff, false, "outbound"},
		{"outbound off keeps file_download", eventFileDownload, outboundOff, false, ""},
		{"downloads off drops file_download", eventFileDownload, downloadsOff, false, "downloads"},
		{"downloads off keeps outbound_link", eventOutboundLink, downloadsOff, false, ""},
		{"interactions off (the default) drops clicks", eventPulseClick, on, false, "interactions"},
		{"interactions off (the default) drops copies", eventPulseCopy, on, false, "interactions"},
		{"interactions off (the default) drops form submits", eventPulseFormSubmit, on, false, "interactions"},
		{"interactions on keeps clicks", eventPulseClick, interactionsOn, false, ""},
		{"interactions on keeps copies", eventPulseCopy, interactionsOn, false, ""},
		{"interactions on keeps form submits", eventPulseFormSubmit, interactionsOn, false, ""},
		{"copy off drops only copies", eventPulseCopy, copyOff, false, "copy"},
		{"copy off keeps clicks", eventPulseClick, copyOff, false, ""},
		{"clicks off drops clicks", eventPulseClick, clicksOff, false, "clicks"},
		{"forms off drops form submits", eventPulseFormSubmit, formsOff, false, "forms"},
		{"scroll off drops nothing here (scroll depth rides the engagement beacon)", "pageview", scrollOff, false, ""},
		{"no switch touches a pageview", "pageview", everythingOff, false, ""},
		{"no switch touches the site's own custom event", "signup", everythingOff, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := settingDrop(tc.event, tc.s, tc.dnt); got != tc.want {
				t.Fatalf("settingDrop(%q) = %q, want %q", tc.event, got, tc.want)
			}
		})
	}
}

// TestIngestEnforcesTheSiteSettings drives the real handler: what the site switched off is answered exactly like a
// stored event and never written, and what it left on is written.
func TestIngestEnforcesTheSiteSettings(t *testing.T) {
	gin.SetMode(gin.TestMode)

	newRouter := func(site *database.Site, stored *[]string) *gin.Engine {
		db := &mockEventStore{
			getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) { return site, nil },
			createEvent: func(ctx context.Context, event *database.Event) error {
				*stored = append(*stored, event.EventName)
				return nil
			},
		}
		r := gin.New()
		r.POST("/events", CreateEventHandler(db, nil, nil, nil, nil, nil, nil, nil))
		return r
	}
	siteWith := func(edit func(*database.Site)) *database.Site {
		s := &database.Site{
			ID: "site-1", Domain: "example.com", UserID: "u1",
			CollectPagePaths: true, CollectReferrers: true, CollectGeoData: "none",
		}
		if edit != nil {
			edit(s)
		}
		return s
	}
	const screen = `"screen":{"width":1440,"height":900}`
	pageview := `{"domain":"example.com","url":"https://example.com/page",` + screen + `}`
	custom := func(name string) string {
		return `{"domain":"example.com","url":"https://example.com/page","name":"` + name + `","props":{"url":"https://elsewhere.example/x"},` + screen + `}`
	}

	cases := []struct {
		name     string
		site     *database.Site
		body     string
		headers  map[string]string
		stored   bool
		dropKind string
	}{
		{"outbound_link on a site with outbound off", siteWith(func(s *database.Site) {
			s.ScriptFeatures = map[string]interface{}{"outbound": false}
		}), custom(eventOutboundLink), nil, false, "outbound"},
		{"outbound_link on a site on defaults", siteWith(nil), custom(eventOutboundLink), nil, true, ""},
		{"file_download on a site with downloads off", siteWith(func(s *database.Site) {
			s.ScriptFeatures = map[string]interface{}{"downloads": false}
		}), custom(eventFileDownload), nil, false, "downloads"},
		{"pulse_click on a site that never turned interactions on", siteWith(nil), custom(eventPulseClick), nil, false, "interactions"},
		{"pulse_click on a site with interactions on", siteWith(func(s *database.Site) {
			s.ScriptFeatures = map[string]interface{}{"interactions": true}
		}), custom(eventPulseClick), nil, true, ""},
		{"pulse_copy on a site with interactions on and copies off", siteWith(func(s *database.Site) {
			s.ScriptFeatures = map[string]interface{}{"interactions": true, "copy": false}
		}), custom(eventPulseCopy), nil, false, "copy"},
		// * Since 05-12-2026 a browser that sends Do Not Track is left out on every site, and one that sends Global
		// * Privacy Control is counted like any other. No setting changes either.
		{"a pageview sending Do Not Track is dropped", siteWith(nil), pageview, map[string]string{"DNT": "1"}, false, "dnt"},
		{"the site's own custom event sending Do Not Track is dropped", siteWith(nil), custom("signup"), map[string]string{"DNT": "1"}, false, "dnt"},
		{"a pageview sending both is dropped, as Do Not Track", siteWith(nil), pageview, map[string]string{"DNT": "1", "Sec-GPC": "1"}, false, "dnt"},
		{"a pageview sending Global Privacy Control is stored", siteWith(nil), pageview, map[string]string{"Sec-GPC": "1"}, true, ""},
		{"DNT: 0 is not the signal", siteWith(nil), pageview, map[string]string{"DNT": "0"}, true, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var before float64
			if tc.dropKind != "" {
				before = testutil.ToFloat64(metrics.IngestSettingDrops.WithLabelValues(tc.dropKind))
			}
			var stored []string
			req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", "https://example.com")
			req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 Chrome/120 Safari/537.36")
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			w := httptest.NewRecorder()
			newRouter(tc.site, &stored).ServeHTTP(w, req)

			assertUniformIngestResponse(t, w, tc.name)
			if got := len(stored) > 0; got != tc.stored {
				t.Fatalf("stored = %v (%v), want %v", got, stored, tc.stored)
			}
			var resp struct {
				C ScriptSettings `json:"c"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			if want := ScriptSettingsFor(tc.site); resp.C != want {
				t.Fatalf("c = %+v, want the site's settings %+v", resp.C, want)
			}
			if tc.dropKind != "" {
				if got := testutil.ToFloat64(metrics.IngestSettingDrops.WithLabelValues(tc.dropKind)) - before; got != 1 {
					t.Fatalf("pulse_ingest_setting_drops_total{kind=%q} rose by %v, want 1", tc.dropKind, got)
				}
			}
		})
	}
}

func TestScriptSettingsHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)

	known := &database.Site{ID: "s1", Domain: "known.example",
		ScriptFeatures: map[string]interface{}{"outbound": false, "interactions": true}}
	onDefaults := &database.Site{ID: "s2", Domain: "defaults.example"}
	var lookups []string
	store := &mockEventStore{getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) {
		lookups = append(lookups, domain)
		switch domain {
		case "known.example":
			return known, nil
		case "defaults.example":
			return onDefaults, nil
		case "broken.example":
			return nil, errors.New("database unavailable")
		}
		return nil, nil
	}}
	r := gin.New()
	r.GET(PathScriptSettings, ScriptSettingsHandler(store))
	get := func(domain string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, PathScriptSettingsPrefix+domain, nil))
		return w
	}

	t.Run("a known site answers its settings, cacheable", func(t *testing.T) {
		w := get("known.example")
		if w.Code != http.StatusOK {
			t.Fatalf("code %d %s", w.Code, w.Body.String())
		}
		if got := w.Header().Get("Cache-Control"); got != "public, max-age=300" {
			t.Fatalf("Cache-Control = %q", got)
		}
		var raw map[string]interface{}
		if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
			t.Fatal(err)
		}
		assertScriptSettingsShape(t, raw, "settings route")
		var got ScriptSettings
		_ = json.Unmarshal(w.Body.Bytes(), &got)
		if got != ScriptSettingsFor(known) {
			t.Fatalf("got %+v, want %+v", got, ScriptSettingsFor(known))
		}
	})
	t.Run("the domain is matched case-insensitively, as ingest matches it", func(t *testing.T) {
		if w := get("KNOWN.Example"); !strings.Contains(w.Body.String(), `"outbound":false`) {
			t.Fatalf("got %s, want known.example's settings", w.Body.String())
		}
	})
	t.Run("an unknown domain is answered byte for byte like a site on defaults", func(t *testing.T) {
		unknown, defaults := get("nobody.example"), get("defaults.example")
		if unknown.Code != http.StatusOK || !bytes.Equal(unknown.Body.Bytes(), defaults.Body.Bytes()) {
			t.Fatalf("unknown %d %s vs defaults %d %s: the route would say which domains use Pulse",
				unknown.Code, unknown.Body.String(), defaults.Code, defaults.Body.String())
		}
		if !reflect.DeepEqual(unknown.Header(), defaults.Header()) {
			t.Fatalf("headers differ: %v vs %v", unknown.Header(), defaults.Header())
		}
	})
	t.Run("a lookup failure is a 503 the edge never caches, never the defaults", func(t *testing.T) {
		w := get("broken.example")
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("got %d Cache-Control=%q %s", w.Code, w.Header().Get("Cache-Control"), w.Body.String())
		}
	})
	t.Run("an overlong domain gets the defaults without a lookup", func(t *testing.T) {
		lookups = nil
		w := get(strings.Repeat("a", MaxDomainLen+1) + ".example")
		if w.Code != http.StatusOK || len(lookups) != 0 {
			t.Fatalf("code %d, lookups %v", w.Code, lookups)
		}
		var got ScriptSettings
		_ = json.Unmarshal(w.Body.Bytes(), &got)
		if got != DefaultScriptSettings() {
			t.Fatalf("got %+v, want the defaults", got)
		}
	})
}

func TestScriptSettingsPathAnswersAnyOriginWithoutCredentials(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(CORSMiddleware(corsTestConfig(), features.Off()))
	r.GET(PathScriptSettings, func(c *gin.Context) { c.Status(http.StatusOK) })

	for _, method := range []string{http.MethodGet, http.MethodOptions} {
		t.Run(method, func(t *testing.T) {
			req := httptest.NewRequest(method, PathScriptSettingsPrefix+"example.com", nil)
			req.Header.Set("Origin", strangerOrigin)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if got := w.Header().Get("Access-Control-Allow-Origin"); got != "*" {
				t.Fatalf("Access-Control-Allow-Origin = %q, want * (an edge-cached echo would refuse the site's other pages)", got)
			}
			if got := w.Header().Get("Access-Control-Allow-Credentials"); got != "" {
				t.Fatalf("Access-Control-Allow-Credentials = %q, want none", got)
			}
			if method == http.MethodOptions && w.Code != http.StatusNoContent {
				t.Fatalf("preflight code %d, want 204", w.Code)
			}
		})
	}
}

func TestRequestLogKeepsTheSettingsDomainOut(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })

	r := gin.New()
	r.Use(RequestLoggerMiddleware())
	r.GET(PathScriptSettings, func(c *gin.Context) { c.Status(http.StatusOK) })
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, PathScriptSettingsPrefix+"secret-site.example", nil))

	if strings.Contains(buf.String(), "secret-site.example") {
		t.Fatalf("the request log names the site: %q", buf.String())
	}
	if !strings.Contains(buf.String(), PathScriptSettingsPrefix+"[REDACTED]") {
		t.Fatalf("the request log line is missing or unredacted: %q", buf.String())
	}
	if got := redactScriptSettingsPath("/api/v1/events"); got != "/api/v1/events" {
		t.Fatalf("another path was redacted: %q", got)
	}
}

func TestScriptFeatureChangesListsOnlyWhatChanged(t *testing.T) {
	before := DefaultScriptSettings()
	after := before
	after.Outbound = false
	after.Interactions = true
	got := scriptFeatureChanges(before, after)
	want := map[string]interface{}{
		"outbound": false, "previous_outbound": true,
		"interactions": true, "previous_interactions": false,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got := scriptFeatureChanges(before, before); len(got) != 0 {
		t.Fatalf("no change listed %v", got)
	}
}
