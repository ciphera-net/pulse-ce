package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"github.com/ciphera/pulse-backend/internal/botfilter"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/ratelimit"
	"github.com/ciphera/pulse-backend/internal/realtime"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/redis/go-redis/v9"
)

// * mockEventStore mocks EventIngestionStore for handler tests.
type mockEventStore struct {
	createQuarantined func(reason string)
	getSiteByDomain   func(ctx context.Context, domain string) (*database.Site, error)
	createEvent       func(ctx context.Context, event *database.Event) error
	verifySite        func(ctx context.Context, siteID string) error
	// verifySiteAt, when set, answers VerifySiteAt itself: the address it was asked about, and whether a site still
	// had it. Without it VerifySiteAt answers from verifySite and reports the site as marked.
	verifySiteAt func(ctx context.Context, siteID, host string) (bool, error)
	// stampFirstVisit, when set, answers StampFirstVisitAt itself: which site and address were stamped, and whether
	// the site still had the address. Without it every stamp is made.
	stampFirstVisit   func(ctx context.Context, siteID, host string, seenAt time.Time) (bool, error)
	getIdentityAnchor func(ctx context.Context, id string) (*database.IdentityAnchor, error)
}

func (m *mockEventStore) StampFirstVisitAt(ctx context.Context, siteID, host string, seenAt time.Time) (bool, error) {
	if m.stampFirstVisit != nil {
		return m.stampFirstVisit(ctx, siteID, host, seenAt)
	}
	return true, nil
}

func (m *mockEventStore) GetIdentityAnchor(ctx context.Context, siteID, id string) (*database.IdentityAnchor, error) {
	if m.getIdentityAnchor != nil {
		return m.getIdentityAnchor(ctx, id)
	}
	return nil, nil
}

// * GetSiteForIngestDomain answers from getSiteByDomain (the field kept its name): the handler's one site lookup.
// * The twin resolution itself is the real query's, proven against Postgres (database/site_ingest_domain_test.go).
func (m *mockEventStore) GetSiteForIngestDomain(ctx context.Context, domain string) (*database.Site, error) {
	if m.getSiteByDomain != nil {
		return m.getSiteByDomain(ctx, domain)
	}
	return nil, nil
}

func (m *mockEventStore) CreateEvent(ctx context.Context, event *database.Event) error {
	if m.createEvent != nil {
		return m.createEvent(ctx, event)
	}
	return nil
}

func (m *mockEventStore) VerifySiteAt(ctx context.Context, siteID, host string) (bool, error) {
	if m.verifySiteAt != nil {
		return m.verifySiteAt(ctx, siteID, host)
	}
	if m.verifySite != nil {
		return true, m.verifySite(ctx, siteID)
	}
	return true, nil
}

func (m *mockEventStore) CreateBlockedEvent(ctx context.Context, event *database.BlockedEvent) error {
	return nil
}

func (m *mockEventStore) CreateQuarantinedEvent(ctx context.Context, event *database.Event, rawUA, reason, method string, confidence float64, metadata map[string]string) error {
	if m.createQuarantined != nil {
		m.createQuarantined(reason)
	}
	return nil
}

func TestCreateEventHandler_InvalidJSON_Returns400(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := &mockEventStore{}
	router := gin.New()
	router.POST("/events", CreateEventHandler(db, nil, nil, nil, nil, nil, nil, nil))

	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader("not json"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://example.com")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400, got %d", w.Code)
	}
}

// * A claim that names no site gets the one refusal, the answer a page outside a registered site gets too, so ingest
// * does not tell whether a domain is registered (R92, 12-12-2026; it answered 404 until then).
func TestCreateEventHandler_SiteNotFound_IsRefusedLikeAPageOutsideASite(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := &mockEventStore{
		getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) {
			return nil, nil
		},
	}
	router := gin.New()
	router.POST("/events", CreateEventHandler(db, nil, nil, nil, nil, nil, nil, nil))

	body := `{"domain":"unknown.com","url":"https://unknown.com/"}`
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://unknown.com")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	requireIngestRefusal(t, "a claim that names no site", w)
}

func TestCreateEventHandler_OriginMismatch_Returns403(t *testing.T) {
	gin.SetMode(gin.TestMode)
	site := &database.Site{
		ID: "site-1", Domain: "example.com", UserID: "u1",
		CollectPagePaths: true, CollectReferrers: false, CollectDeviceInfo: false,
		CollectGeoData: "none", CollectScreenResolution: false, FilterBots: false,
	}
	db := &mockEventStore{
		getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) {
			return site, nil
		},
	}
	router := gin.New()
	router.POST("/events", CreateEventHandler(db, nil, nil, nil, nil, nil, nil, nil))

	body := `{"domain":"example.com","url":"https://example.com/"}`
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://evil.com")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Errorf("expected 403, got %d", w.Code)
	}
}

func TestCreateEventHandler_ValidRequest_Returns202(t *testing.T) {
	gin.SetMode(gin.TestMode)
	site := &database.Site{
		ID: "site-1", Domain: "example.com", UserID: "u1",
		CollectPagePaths: true, CollectReferrers: false, CollectDeviceInfo: false,
		CollectGeoData: "none", CollectScreenResolution: false, FilterBots: false,
	}
	var createdEvent *database.Event
	db := &mockEventStore{
		getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) {
			return site, nil
		},
		createEvent: func(ctx context.Context, event *database.Event) error {
			createdEvent = event
			return nil
		},
	}
	router := gin.New()
	router.POST("/events", CreateEventHandler(db, nil, nil, nil, nil, nil, nil, nil))

	body := `{"domain":"example.com","url":"https://example.com/page"}`
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://example.com")
	req.Header.Set("User-Agent", "Mozilla/5.0")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Errorf("expected 202, got %d: %s", w.Code, w.Body.String())
	}
	if createdEvent == nil {
		t.Fatal("CreateEvent was not called")
	}
	if createdEvent.SiteID != "site-1" || createdEvent.Path != "/page" {
		t.Errorf("event: site_id=%s path=%s", createdEvent.SiteID, createdEvent.Path)
	}
	if createdEvent.EventName != "pageview" {
		t.Errorf("event: expected event_name=pageview when name omitted, got %q", createdEvent.EventName)
	}
	var resp map[string]interface{}
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	// * The ingest endpoint answers every successfully-handled request identically —
	// * stored, quarantined, deduped, page-rule-excluded or test traffic. See
	// * TestIngestResponseIsVerdictInvariant.
	if resp["status"] != "queued" {
		t.Errorf("response status: %v", resp["status"])
	}
	if resp["id"] == nil || resp["id"] == "" {
		t.Error("response must carry the event id")
	}
}

func TestCreateEventHandler_CustomEventName_Returns202(t *testing.T) {
	gin.SetMode(gin.TestMode)
	site := &database.Site{
		ID: "site-1", Domain: "example.com", UserID: "u1",
		CollectPagePaths: true, CollectReferrers: false, CollectDeviceInfo: false,
		CollectGeoData: "none", CollectScreenResolution: false, FilterBots: false,
	}
	var createdEvent *database.Event
	db := &mockEventStore{
		getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) {
			return site, nil
		},
		createEvent: func(ctx context.Context, event *database.Event) error {
			createdEvent = event
			return nil
		},
	}
	router := gin.New()
	router.POST("/events", CreateEventHandler(db, nil, nil, nil, nil, nil, nil, nil))

	body := `{"domain":"example.com","url":"https://example.com/signup","name":"signup_click"}`
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://example.com")
	req.Header.Set("User-Agent", "Mozilla/5.0")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Errorf("expected 202, got %d: %s", w.Code, w.Body.String())
	}
	if createdEvent == nil {
		t.Fatal("CreateEvent was not called")
	}
	if createdEvent.EventName != "signup_click" {
		t.Errorf("event: expected event_name=signup_click, got %q", createdEvent.EventName)
	}
}

func TestCreateEventHandler_InvalidEventName_Returns400(t *testing.T) {
	gin.SetMode(gin.TestMode)
	site := &database.Site{
		ID: "site-1", Domain: "example.com", UserID: "u1",
		CollectPagePaths: true, CollectReferrers: false, CollectDeviceInfo: false,
		CollectGeoData: "none", CollectScreenResolution: false, FilterBots: false,
	}
	db := &mockEventStore{
		getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) {
			return site, nil
		},
	}
	router := gin.New()
	router.POST("/events", CreateEventHandler(db, nil, nil, nil, nil, nil, nil, nil))

	body := `{"domain":"example.com","url":"https://example.com/","name":"bad name"}`
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://example.com")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for invalid event name, got %d: %s", w.Code, w.Body.String())
	}
}

func TestCreateEventHandler_GetSiteError_Returns500(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := &mockEventStore{
		getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) {
			return nil, sql.ErrConnDone
		},
	}
	router := gin.New()
	router.POST("/events", CreateEventHandler(db, nil, nil, nil, nil, nil, nil, nil))

	body := `{"domain":"example.com","url":"https://example.com/"}`
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://example.com")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Errorf("expected 500, got %d", w.Code)
	}
}

func TestParseDeviceType(t *testing.T) {
	tests := []struct {
		ua     string
		width  int
		height int
		want   string
	}{
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 14_0 like Mac OS X)", 375, 667, "mobile"},
		{"Mozilla/5.0 (iPad; CPU OS 14_0 like Mac OS X)", 768, 1024, "tablet"},
		{"Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/120.0", 1920, 1080, "desktop"},
		{"", 100, 100, "mobile"},
	}
	for _, tt := range tests {
		got := parseDeviceType(tt.ua, tt.width, tt.height)
		if got != tt.want {
			t.Errorf("parseDeviceType(%q, %d, %d) = %q, want %q", tt.ua, tt.width, tt.height, got, tt.want)
		}
	}
}

func TestParseBrowser(t *testing.T) {
	tests := []struct {
		ua   string
		want string
	}{
		{"Mozilla/5.0 Chrome/120.0", "Chrome"},
		{"Mozilla/5.0 Firefox/121.0", "Firefox"},
		{"Mozilla/5.0 Safari/537.36", "Safari"},
		{"Mozilla/5.0 Edg/120.0", "Edge"},
		{"Unknown", ""},
		// In-app browsers: must match before generic Chrome/Safari
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 [FBAN/FBIOS;FBAV/438.0.0;FBBV/570840369;FBDV/iPhone14,2;FBMD/iPhone;FBSN/iOS;FBSV/17.0;FBSS/3;FBID/phone;FBLC/en_US;FBOP/5]", "Facebook Browser"},
		{"Mozilla/5.0 (Linux; Android 13; Pixel 7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Mobile Safari/537.36 FB_IAB/FB4A;FBAV/438.0.0.41.116;", "Facebook Browser"},
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 Instagram 312.0.0.0.0 (iPhone14,2; iOS 17_0; en_US)", "Instagram Browser"},
		{"Mozilla/5.0 (Linux; Android 13; Pixel 7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Mobile Safari/537.36 Instagram 312.0.0.0.0 Android", "Instagram Browser"},
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 Barcelona 338.0.0.0.0", "Threads Browser"},
		{"Mozilla/5.0 (Linux; Android 13) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Mobile Safari/537.36 BytedanceWebview/d8a21c6", "TikTok Browser"},
		{"Mozilla/5.0 (Linux; Android 13) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Mobile Safari/537.36 musical_ly_2023", "TikTok Browser"},
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Snapchat/12.70.0", "Snapchat Browser"},
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 Twitter for iPhone", "Twitter Browser"},
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 LinkedInApp/9.29.4213", "LinkedIn Browser"},
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148 Pinterest/11.14", "Pinterest Browser"},
		{"Mozilla/5.0 (Linux; Android 13) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 MicroMessenger/8.0.44", "WeChat Browser"},
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 Line/14.5.0", "Line Browser"},
	}
	for _, tt := range tests {
		got := parseBrowser(tt.ua)
		if got != tt.want {
			t.Errorf("parseBrowser(%q) = %q, want %q", tt.ua, got, tt.want)
		}
	}
}

func TestParseOS(t *testing.T) {
	tests := []struct {
		ua   string
		want string
	}{
		{"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36", "Windows"},
		{"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36", "macOS"},
		{"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36", "Linux"},
		// Real Android UAs contain "Linux" — must still detect as Android
		{"Mozilla/5.0 (Linux; Android 13; Pixel 7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Mobile Safari/537.36", "Android"},
		// Real iOS UAs contain "like Mac OS X" — must still detect as iOS
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Mobile/15E148 Safari/604.1", "iOS"},
		{"Mozilla/5.0 (iPad; CPU OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Mobile/15E148 Safari/604.1", "iOS"},
		{"Unknown", ""},
	}
	for _, tt := range tests {
		got := parseOS(tt.ua)
		if got != tt.want {
			t.Errorf("parseOS(%q) = %q, want %q", tt.ua, got, tt.want)
		}
	}
}

func TestParseOSWithHint(t *testing.T) {
	// Real iPadOS 13+ Safari UA is byte-identical to macOS desktop Safari.
	iPadSafariUA := "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.2 Safari/605.1.15"

	// Without the hint, it's classified as macOS (server can't tell).
	if got := parseOS(iPadSafariUA); got != "macOS" {
		t.Errorf("parseOS iPad UA without hint = %q, want macOS", got)
	}

	// With the iPadOS hint, it's correctly mapped to iOS.
	if got := parseOSWithHint(iPadSafariUA, "iPadOS"); got != "iOS" {
		t.Errorf("parseOSWithHint iPad UA with iPadOS hint = %q, want iOS", got)
	}

	// Empty hint falls through to UA parsing.
	if got := parseOSWithHint(iPadSafariUA, ""); got != "macOS" {
		t.Errorf("parseOSWithHint iPad UA with empty hint = %q, want macOS", got)
	}

	// Untrusted hint values are ignored — only "iPadOS" is honored.
	if got := parseOSWithHint(iPadSafariUA, "Windows"); got != "macOS" {
		t.Errorf("parseOSWithHint iPad UA with spoofed hint should fall through = %q, want macOS", got)
	}
	if got := parseOSWithHint("Mozilla/5.0 (X11; Linux x86_64) Chrome/120.0.0.0", "Linux"); got != "Linux" {
		t.Errorf("parseOSWithHint Linux UA with Linux hint = %q, want Linux (from UA, hint ignored)", got)
	}
}

func TestParseDeviceTypeWithHint(t *testing.T) {
	iPadSafariUA := "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.2 Safari/605.1.15"

	// iPad Pro 12.9" (1024 width) falls into "desktop" in the width-based fallback without the hint.
	if got := parseDeviceType(iPadSafariUA, 1024, 1366); got != "desktop" {
		t.Errorf("parseDeviceType iPad Pro 12.9 without hint = %q, want desktop (demonstrates the bug the hint fixes)", got)
	}

	// With the hint, it's forced to "tablet" regardless of screen width.
	if got := parseDeviceTypeWithHint(iPadSafariUA, 1024, 1366, "iPadOS"); got != "tablet" {
		t.Errorf("parseDeviceTypeWithHint iPad Pro 12.9 with hint = %q, want tablet", got)
	}
	if got := parseDeviceTypeWithHint(iPadSafariUA, 834, 1194, "iPadOS"); got != "tablet" {
		t.Errorf("parseDeviceTypeWithHint iPad Pro 11 with hint = %q, want tablet", got)
	}
	if got := parseDeviceTypeWithHint(iPadSafariUA, 744, 1133, "iPadOS"); got != "tablet" {
		t.Errorf("parseDeviceTypeWithHint iPad mini with hint = %q, want tablet (overrides width<768 mobile fallback)", got)
	}

	// Empty/untrusted hints fall through.
	if got := parseDeviceTypeWithHint(iPadSafariUA, 1024, 1366, ""); got != "desktop" {
		t.Errorf("parseDeviceTypeWithHint with empty hint = %q, want desktop", got)
	}
	if got := parseDeviceTypeWithHint(iPadSafariUA, 1024, 1366, "Windows"); got != "desktop" {
		t.Errorf("parseDeviceTypeWithHint with spoofed hint = %q, want desktop", got)
	}
}

func TestFormatReferrer(t *testing.T) {
	tests := []struct {
		source string
		want   string
	}{
		{"linkedin", "LinkedIn"},
		{"youtube", "YouTube"},
		{"unknown", "Unknown"},
		// AI assistants and search tools
		{"chatgpt", "ChatGPT"},
		{"openai", "ChatGPT"},
		{"perplexity", "Perplexity"},
		{"claude", "Claude"},
		{"anthropic", "Claude"},
		{"gemini", "Gemini"},
		{"copilot", "Copilot"},
		{"deepseek", "DeepSeek"},
		{"grok", "Grok"},
		{"meta_ai", "Meta AI"},
		{"phind", "Phind"},
	}
	for _, tt := range tests {
		got := formatReferrer(tt.source)
		if got != tt.want {
			t.Errorf("formatReferrer(%q) = %q, want %q", tt.source, got, tt.want)
		}
	}
}

func TestGetCountry_BunnyCDN(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c.Request.Header.Set("cdn-requestcountrycode", "us")

	got := getCountry(c)
	if got != "US" {
		t.Errorf("getCountry() = %q, want %q", got, "US")
	}
}

func TestGetCountry_XX_Filtered(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c.Request.Header.Set("cdn-requestcountrycode", "XX")

	got := getCountry(c)
	if got != "" {
		t.Errorf("getCountry() with XX = %q, want empty", got)
	}
}

func TestGetCountry_GenericFallback(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c.Request.Header.Set("X-Country", "DE")

	got := getCountry(c)
	if got != "DE" {
		t.Errorf("getCountry() = %q, want %q", got, "DE")
	}
}

func TestGetCity_NoMaxMind_GenericFallback(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c.Request.Header.Set("X-City", "Berlin")

	got := getCity(c)
	if got != "Berlin" {
		t.Errorf("getCity() = %q, want %q", got, "Berlin")
	}
}

func TestGetRegion_NoMaxMind_GenericFallback(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c.Request.Header.Set("X-Region", "BE")

	got := getRegion(c)
	if got != "BE" {
		t.Errorf("getRegion() = %q, want %q", got, "BE")
	}
}

func TestCreateEventHandler_URLField_ExtractsPath(t *testing.T) {
	gin.SetMode(gin.TestMode)
	site := &database.Site{
		ID: "site-1", Domain: "example.com", UserID: "u1",
		CollectPagePaths: true, CollectReferrers: false, CollectDeviceInfo: false,
		CollectGeoData: "none", CollectScreenResolution: false, FilterBots: false,
	}
	var createdEvent *database.Event
	db := &mockEventStore{
		getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) {
			return site, nil
		},
		createEvent: func(ctx context.Context, event *database.Event) error {
			createdEvent = event
			return nil
		},
	}
	router := gin.New()
	router.POST("/events", CreateEventHandler(db, nil, nil, nil, nil, nil, nil, nil))

	body := `{"domain":"example.com","url":"https://example.com/blog/post?utm_source=twitter&fbclid=abc123"}`
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://example.com")
	req.Header.Set("User-Agent", "Mozilla/5.0")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Errorf("expected 202, got %d: %s", w.Code, w.Body.String())
	}
	if createdEvent == nil {
		t.Fatal("CreateEvent was not called")
	}
	if createdEvent.Path != "/blog/post" {
		t.Errorf("expected path /blog/post, got %q", createdEvent.Path)
	}
}

func TestCreateEventHandler_URLField_StripsTrailingSlash(t *testing.T) {
	gin.SetMode(gin.TestMode)
	site := &database.Site{
		ID: "site-1", Domain: "example.com", UserID: "u1",
		CollectPagePaths: true, CollectReferrers: false, CollectDeviceInfo: false,
		CollectGeoData: "none", CollectScreenResolution: false, FilterBots: false,
	}
	var createdEvent *database.Event
	db := &mockEventStore{
		getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) {
			return site, nil
		},
		createEvent: func(ctx context.Context, event *database.Event) error {
			createdEvent = event
			return nil
		},
	}
	router := gin.New()
	router.POST("/events", CreateEventHandler(db, nil, nil, nil, nil, nil, nil, nil))

	body := `{"domain":"example.com","url":"https://example.com/about/"}`
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://example.com")
	req.Header.Set("User-Agent", "Mozilla/5.0")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Errorf("expected 202, got %d: %s", w.Code, w.Body.String())
	}
	if createdEvent == nil {
		t.Fatal("CreateEvent was not called")
	}
	if createdEvent.Path != "/about" {
		t.Errorf("expected path /about, got %q", createdEvent.Path)
	}
}

func TestCreateEventHandler_URLField_RootSlashPreserved(t *testing.T) {
	gin.SetMode(gin.TestMode)
	site := &database.Site{
		ID: "site-1", Domain: "example.com", UserID: "u1",
		CollectPagePaths: true, CollectReferrers: false, CollectDeviceInfo: false,
		CollectGeoData: "none", CollectScreenResolution: false, FilterBots: false,
	}
	var createdEvent *database.Event
	db := &mockEventStore{
		getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) {
			return site, nil
		},
		createEvent: func(ctx context.Context, event *database.Event) error {
			createdEvent = event
			return nil
		},
	}
	router := gin.New()
	router.POST("/events", CreateEventHandler(db, nil, nil, nil, nil, nil, nil, nil))

	body := `{"domain":"example.com","url":"https://example.com/"}`
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://example.com")
	req.Header.Set("User-Agent", "Mozilla/5.0")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Errorf("expected 202, got %d: %s", w.Code, w.Body.String())
	}
	if createdEvent == nil {
		t.Fatal("CreateEvent was not called")
	}
	if createdEvent.Path != "/" {
		t.Errorf("expected path /, got %q", createdEvent.Path)
	}
}

func TestCreateEventHandler_SelfReferralFiltered(t *testing.T) {
	gin.SetMode(gin.TestMode)
	site := &database.Site{
		ID: "site-1", Domain: "example.com", UserID: "u1",
		CollectPagePaths: true, CollectReferrers: true, CollectDeviceInfo: false,
		CollectGeoData: "none", CollectScreenResolution: false, FilterBots: false,
	}
	var createdEvent *database.Event
	db := &mockEventStore{
		getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) {
			return site, nil
		},
		createEvent: func(ctx context.Context, event *database.Event) error {
			createdEvent = event
			return nil
		},
	}
	router := gin.New()
	router.POST("/events", CreateEventHandler(db, nil, nil, nil, nil, nil, nil, nil))

	body := `{"domain":"example.com","url":"https://example.com/page","referrer":"https://www.example.com/about"}`
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://example.com")
	req.Header.Set("User-Agent", "Mozilla/5.0")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Errorf("expected 202, got %d: %s", w.Code, w.Body.String())
	}
	if createdEvent == nil {
		t.Fatal("CreateEvent was not called")
	}
	// Self-referral is filtered out, then the null-referrer fallback labels it
	// as "Shared Link" (path is /page, not /) since collect_referrers is enabled
	if createdEvent.Referrer == nil {
		t.Fatal("expected self-referral to be labeled as Shared Link, got nil")
	}
	if *createdEvent.Referrer != "Shared Link" {
		t.Errorf("expected self-referral to be labeled as Shared Link, got %q", *createdEvent.Referrer)
	}
}

func TestCreateEventHandler_ExternalReferrerKept(t *testing.T) {
	gin.SetMode(gin.TestMode)
	site := &database.Site{
		ID: "site-1", Domain: "example.com", UserID: "u1",
		CollectPagePaths: true, CollectReferrers: true, CollectDeviceInfo: false,
		CollectGeoData: "none", CollectScreenResolution: false, FilterBots: false,
	}
	var createdEvent *database.Event
	db := &mockEventStore{
		getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) {
			return site, nil
		},
		createEvent: func(ctx context.Context, event *database.Event) error {
			createdEvent = event
			return nil
		},
	}
	router := gin.New()
	router.POST("/events", CreateEventHandler(db, nil, nil, nil, nil, nil, nil, nil))

	body := `{"domain":"example.com","url":"https://example.com/page","referrer":"https://google.com/search?q=test"}`
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://example.com")
	req.Header.Set("User-Agent", "Mozilla/5.0")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Errorf("expected 202, got %d: %s", w.Code, w.Body.String())
	}
	if createdEvent == nil {
		t.Fatal("CreateEvent was not called")
	}
	if createdEvent.Referrer == nil {
		t.Fatal("expected external referrer to be kept, got nil")
	}
	if *createdEvent.Referrer != "google.com" {
		t.Errorf("expected referrer 'google.com', got %q", *createdEvent.Referrer)
	}
}

func TestCreateEventHandler_404DetectedFromTitle(t *testing.T) {
	gin.SetMode(gin.TestMode)
	site := &database.Site{
		ID: "site-1", Domain: "example.com", UserID: "u1",
		CollectPagePaths: true, CollectReferrers: false, CollectDeviceInfo: false,
		CollectGeoData: "none", CollectScreenResolution: false, FilterBots: false,
	}
	var createdEvents []*database.Event
	db := &mockEventStore{
		getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) {
			return site, nil
		},
		createEvent: func(ctx context.Context, event *database.Event) error {
			createdEvents = append(createdEvents, event)
			return nil
		},
	}
	router := gin.New()
	router.POST("/events", CreateEventHandler(db, nil, nil, nil, nil, nil, nil, nil))

	body := `{"domain":"example.com","url":"https://example.com/nonexistent","title":"404 - Page Not Found"}`
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://example.com")
	req.Header.Set("User-Agent", "Mozilla/5.0")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Errorf("expected 202, got %d: %s", w.Code, w.Body.String())
	}
	if len(createdEvents) != 2 {
		t.Fatalf("expected 2 events (pageview + 404), got %d", len(createdEvents))
	}
	if createdEvents[0].EventName != "pageview" {
		t.Errorf("first event: expected event_name=pageview, got %q", createdEvents[0].EventName)
	}
	if createdEvents[1].EventName != "404" {
		t.Errorf("second event: expected event_name=404, got %q", createdEvents[1].EventName)
	}
	if createdEvents[1].Path != "/nonexistent" {
		t.Errorf("404 event: expected path /nonexistent, got %q", createdEvents[1].Path)
	}
}

func TestCreateEventHandler_NormalTitleNo404(t *testing.T) {
	gin.SetMode(gin.TestMode)
	site := &database.Site{
		ID: "site-1", Domain: "example.com", UserID: "u1",
		CollectPagePaths: true, CollectReferrers: false, CollectDeviceInfo: false,
		CollectGeoData: "none", CollectScreenResolution: false, FilterBots: false,
	}
	var createdEvents []*database.Event
	db := &mockEventStore{
		getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) {
			return site, nil
		},
		createEvent: func(ctx context.Context, event *database.Event) error {
			createdEvents = append(createdEvents, event)
			return nil
		},
	}
	router := gin.New()
	router.POST("/events", CreateEventHandler(db, nil, nil, nil, nil, nil, nil, nil))

	body := `{"domain":"example.com","url":"https://example.com/about","title":"About Us - Example"}`
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://example.com")
	req.Header.Set("User-Agent", "Mozilla/5.0")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Errorf("expected 202, got %d: %s", w.Code, w.Body.String())
	}
	if len(createdEvents) != 1 {
		t.Fatalf("expected 1 event (just pageview), got %d", len(createdEvents))
	}
	if createdEvents[0].EventName != "pageview" {
		t.Errorf("expected event_name=pageview, got %q", createdEvents[0].EventName)
	}
}

func TestCreateEventHandler_AutoVerifiesUnverifiedSite(t *testing.T) {
	gin.SetMode(gin.TestMode)

	mr := miniredis.RunT(t)
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rc.Close()
	tracker := realtime.NewTracker(rc)
	defer tracker.Close()

	site := &database.Site{
		ID: "site-1", Domain: "example.com", UserID: "u1",
		CollectPagePaths: true, CollectReferrers: false, CollectDeviceInfo: false,
		CollectGeoData: "none", CollectScreenResolution: false, FilterBots: false,
		IsVerified: false,
	}

	var verifyCalled atomic.Int32
	db := &mockEventStore{
		getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) {
			return site, nil
		},
		verifySite: func(ctx context.Context, siteID string) error {
			verifyCalled.Add(1)
			return nil
		},
	}

	router := gin.New()
	router.POST("/events", CreateEventHandler(db, nil, nil, nil, tracker, nil, nil, nil))

	body := `{"domain":"example.com","url":"https://example.com/","session_id":"aaaa-bbbb-cccc-dddd"}`
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://example.com")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", w.Code, w.Body.String())
	}

	time.Sleep(100 * time.Millisecond)

	if got := verifyCalled.Load(); got != 1 {
		t.Errorf("expected verifySite called 1 time, got %d", got)
	}
	if !mr.Exists("pulse:verify:site-1") {
		t.Error("expected Redis key pulse:verify:site-1 to exist")
	}
}

// The verified mark is asked for with the address the request read, and a site that no longer has it is not marked:
// the minute's hold goes, so the next request, for the address the site has now, can mark it.
//
// MUTATION CHECK: mark by the site's id alone (pass no address, or ignore `marked`) and the address goes red, or the
// hold is still there after a refusal; let the hold go whatever the mark answered and the first case's last check
// goes red (that check runs the function to its end, so it does not depend on when the handler's goroutine ends).
func TestCreateEventHandler_VerifiesOnlyTheAddressTheRequestRead(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		label    string
		marked   bool
		wantHold bool
	}{
		{"the site still has the address: marked, and held for the minute", true, true},
		{"the site has another address by now: not marked, and not held", false, false},
	} {
		mr := miniredis.RunT(t)
		rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		tracker := realtime.NewTracker(rc)

		site := &database.Site{ID: "site-1", Domain: "example.com", UserID: "u1", CollectPagePaths: true, CollectGeoData: "none"}
		asked := make(chan string, 4)
		db := &mockEventStore{
			getSiteByDomain: func(context.Context, string) (*database.Site, error) { return site, nil },
			verifySiteAt: func(_ context.Context, siteID, host string) (bool, error) {
				asked <- siteID + " at " + host
				return tc.marked, nil
			},
		}
		router := gin.New()
		router.POST("/events", CreateEventHandler(db, nil, nil, nil, tracker, nil, nil, nil))
		req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(`{"domain":"example.com","url":"https://example.com/"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://example.com")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusAccepted {
			t.Fatalf("%s: status %d: %s", tc.label, w.Code, w.Body.String())
		}
		select {
		case got := <-asked:
			if got != "site-1 at example.com" {
				t.Errorf("%s: the mark was asked for %q, want the site with the address the request read", tc.label, got)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s: the mark was never asked for", tc.label)
		}
		// The goroutine ends a moment after the store answered.
		deadline := time.Now().Add(2 * time.Second)
		for mr.Exists(siteVerifyKey("site-1")) != tc.wantHold && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if got := mr.Exists(siteVerifyKey("site-1")); got != tc.wantHold {
			t.Errorf("%s: the minute's hold exists = %v, want %v", tc.label, got, tc.wantHold)
		}
		// * The same once more, without the goroutine: the function itself, run to its end on a hold that is free
		// * again, so what it leaves behind is read after it has finished and not while it may still be running.
		mr.FlushAll()
		autoVerifySite(rc, db, "site-1", "example.com")
		if got := <-asked; got != "site-1 at example.com" {
			t.Errorf("%s: run to its end, the mark was asked for %q", tc.label, got)
		}
		if got := mr.Exists(siteVerifyKey("site-1")); got != tc.wantHold {
			t.Errorf("%s: run to its end, the minute's hold exists = %v, want %v", tc.label, got, tc.wantHold)
		}
		tracker.Close()
		_ = rc.Close()
	}
}

func TestCreateEventHandler_SkipsVerifyForAlreadyVerifiedSite(t *testing.T) {
	gin.SetMode(gin.TestMode)

	mr := miniredis.RunT(t)
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rc.Close()
	tracker := realtime.NewTracker(rc)
	defer tracker.Close()

	site := &database.Site{
		ID: "site-1", Domain: "example.com", UserID: "u1",
		CollectPagePaths: true, CollectReferrers: false, CollectDeviceInfo: false,
		CollectGeoData: "none", CollectScreenResolution: false, FilterBots: false,
		IsVerified: true,
	}

	var verifyCalled atomic.Int32
	db := &mockEventStore{
		getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) {
			return site, nil
		},
		verifySite: func(ctx context.Context, siteID string) error {
			verifyCalled.Add(1)
			return nil
		},
	}

	router := gin.New()
	router.POST("/events", CreateEventHandler(db, nil, nil, nil, tracker, nil, nil, nil))

	body := `{"domain":"example.com","url":"https://example.com/","session_id":"aaaa-bbbb-cccc-dddd"}`
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://example.com")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", w.Code, w.Body.String())
	}

	time.Sleep(100 * time.Millisecond)

	if got := verifyCalled.Load(); got != 0 {
		t.Errorf("expected verifySite NOT called for verified site, got %d calls", got)
	}
}

func TestCreateEventHandler_DedupsPreventsMultipleVerifyCalls(t *testing.T) {
	gin.SetMode(gin.TestMode)

	mr := miniredis.RunT(t)
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rc.Close()
	tracker := realtime.NewTracker(rc)
	defer tracker.Close()

	site := &database.Site{
		ID: "site-1", Domain: "example.com", UserID: "u1",
		CollectPagePaths: true, CollectReferrers: false, CollectDeviceInfo: false,
		CollectGeoData: "none", CollectScreenResolution: false, FilterBots: false,
		IsVerified: false,
	}

	var verifyCalled atomic.Int32
	db := &mockEventStore{
		getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) {
			return site, nil
		},
		verifySite: func(ctx context.Context, siteID string) error {
			verifyCalled.Add(1)
			return nil
		},
	}

	router := gin.New()
	router.POST("/events", CreateEventHandler(db, nil, nil, nil, tracker, nil, nil, nil))

	// * Fire 5 concurrent requests to test SETNX under real contention
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body := `{"domain":"example.com","url":"https://example.com/","session_id":"aaaa-bbbb-cccc-dddd"}`
			req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", "https://example.com")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
		}()
	}
	wg.Wait()

	time.Sleep(200 * time.Millisecond)

	if got := verifyCalled.Load(); got != 1 {
		t.Errorf("expected verifySite called exactly 1 time (dedup), got %d", got)
	}
}

// ingestDropCount reads one pulse_ingest_dropped_total cell.
//
// The repo vendors client_model (dto) but deliberately NOT client_golang/testutil —
// pulling testutil in adds a vendored module for one assertion. This is the same
// idiom internal/jobs/worker_metrics_test.go uses.
func ingestDropCount(t *testing.T, reason string) float64 {
	t.Helper()
	c, err := metrics.IngestDropped.GetMetricWithLabelValues(reason)
	if err != nil {
		t.Fatalf("GetMetricWithLabelValues(%q): %v", reason, err)
	}
	var m dto.Metric
	if err := c.(prometheus.Metric).Write(&m); err != nil {
		t.Fatalf("write counter: %v", err)
	}
	return m.GetCounter().GetValue()
}

// TestCreateEventHandler_HardCeilingReached_Returns402 is the POSITIVE half of the
// fail-open change: ingestion still refuses, but only at the hard ceiling. Without
// it, "we stopped dropping at the plan limit" would be indistinguishable from "we
// deleted enforcement", and the negative test below would pass on a limiter that
// does nothing at all.
func TestCreateEventHandler_HardCeilingReached_Returns402(t *testing.T) {
	gin.SetMode(gin.TestMode)
	orgID := "org-1"
	site := &database.Site{
		ID: "site-1", Domain: "example.com", UserID: "u1",
		OrganizationID:   &orgID,
		CollectPagePaths: true, CollectReferrers: false, CollectDeviceInfo: false,
		CollectGeoData: "none", CollectScreenResolution: false, FilterBots: false,
	}
	db := &mockEventStore{
		getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) {
			return site, nil
		},
	}

	// Set up miniredis with the HARD-CEILING flag (10,000 = 2 x the 5,000 free limit).
	mr := miniredis.RunT(t)
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rc.Close()

	limiter := ratelimit.NewPageviewLimiter(rc)
	limiter.SetOverHardLimit(context.Background(), orgID, 10_500, 10_000)

	before := ingestDropCount(t, "over_hard_ceiling")

	router := gin.New()
	router.POST("/events", CreateEventHandler(db, nil, nil, limiter, nil, nil, nil, nil))

	body := `{"domain":"example.com","url":"https://example.com/page"}`
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://example.com")
	req.Header.Set("User-Agent", "Mozilla/5.0")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusPaymentRequired {
		t.Errorf("expected 402, got %d: %s", w.Code, w.Body.String())
	}
	// A silent drop is the defect this whole change exists to remove: the refusal
	// must be countable, or it is invisible to every alert we could write.
	if got := ingestDropCount(t, "over_hard_ceiling"); got != before+1 {
		t.Errorf("pulse_ingest_dropped_total{reason=over_hard_ceiling}: want %v, got %v", before+1, got)
	}
}

// TestCreateEventHandler_OverPlanLimitButUnderCeiling_Returns202 is the regression
// test for the 15-08-2026 incident's data-destruction half. Being over the plan
// limit used to set the flag this path read, so a paying customer whose renewal
// webhook was dropped had their pageviews 402'd and destroyed. Now only the ceiling
// flag exists, and a limiter that has never seen this org must let the event through.
func TestCreateEventHandler_OverPlanLimitButUnderCeiling_Returns202(t *testing.T) {
	gin.SetMode(gin.TestMode)
	orgID := "org-over-plan"
	site := &database.Site{
		ID: "site-1", Domain: "example.com", UserID: "u1",
		OrganizationID:   &orgID,
		CollectPagePaths: true, CollectReferrers: false, CollectDeviceInfo: false,
		CollectGeoData: "none", CollectScreenResolution: false, FilterBots: false,
	}
	stored := false
	db := &mockEventStore{
		getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) { return site, nil },
		createEvent: func(ctx context.Context, event *database.Event) error {
			stored = true
			return nil
		},
	}

	mr := miniredis.RunT(t)
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rc.Close()

	// The org is over its plan limit — which the usage checker now expresses by
	// setting NO flag at all. The pre-15-08 key is deliberately written here: an old
	// pod mid-rollout can still be writing it, and a new pod must ignore it.
	if err := rc.Set(context.Background(), "pulse:org_over_limit:"+orgID, "1", time.Hour).Err(); err != nil {
		t.Fatalf("seed legacy flag: %v", err)
	}

	limiter := ratelimit.NewPageviewLimiter(rc)

	router := gin.New()
	router.POST("/events", CreateEventHandler(db, nil, nil, limiter, nil, nil, nil, nil))

	body := `{"domain":"example.com","url":"https://example.com/page"}`
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://example.com")
	req.Header.Set("User-Agent", "Mozilla/5.0")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Fatalf("over plan limit but under ceiling must be accepted: got %d: %s", w.Code, w.Body.String())
	}
	if !stored {
		t.Error("event was accepted but never stored — the drop this change removes")
	}
}

func TestCreateEventHandler_PageviewLimitNotReached_Returns202(t *testing.T) {
	gin.SetMode(gin.TestMode)
	orgID := "org-1"
	site := &database.Site{
		ID: "site-1", Domain: "example.com", UserID: "u1",
		OrganizationID:   &orgID,
		CollectPagePaths: true, CollectReferrers: false, CollectDeviceInfo: false,
		CollectGeoData: "none", CollectScreenResolution: false, FilterBots: false,
	}
	db := &mockEventStore{
		getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) {
			return site, nil
		},
		createEvent: func(ctx context.Context, event *database.Event) error {
			return nil
		},
	}

	// Set up miniredis WITHOUT the over-limit flag
	mr := miniredis.RunT(t)
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rc.Close()

	limiter := ratelimit.NewPageviewLimiter(rc)

	router := gin.New()
	router.POST("/events", CreateEventHandler(db, nil, nil, limiter, nil, nil, nil, nil))

	body := `{"domain":"example.com","url":"https://example.com/page"}`
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://example.com")
	req.Header.Set("User-Agent", "Mozilla/5.0")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Errorf("expected 202, got %d: %s", w.Code, w.Body.String())
	}
}

func TestCreateEventHandler_NoOrgID_SkipsPageviewLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	site := &database.Site{
		ID: "site-1", Domain: "example.com", UserID: "u1",
		OrganizationID:   nil, // no org — legacy site
		CollectPagePaths: true, CollectReferrers: false, CollectDeviceInfo: false,
		CollectGeoData: "none", CollectScreenResolution: false, FilterBots: false,
	}
	db := &mockEventStore{
		getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) {
			return site, nil
		},
		createEvent: func(ctx context.Context, event *database.Event) error {
			return nil
		},
	}

	mr := miniredis.RunT(t)
	rc := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rc.Close()

	limiter := ratelimit.NewPageviewLimiter(rc)

	router := gin.New()
	router.POST("/events", CreateEventHandler(db, nil, nil, limiter, nil, nil, nil, nil))

	body := `{"domain":"example.com","url":"https://example.com/page"}`
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://example.com")
	req.Header.Set("User-Agent", "Mozilla/5.0")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusAccepted {
		t.Errorf("expected 201 (no org = skip limit), got %d: %s", w.Code, w.Body.String())
	}
}

// * Ensure *database.Client implements EventIngestionStore at compile time.
var _ EventIngestionStore = (*database.Client)(nil)

// * TestMonthlySessionSecretDifferentAcrossMonths verifies the per-month derivation
// * produces unrelated secrets for distinct months (HMAC guarantee). This is the
// * property that bounds blast radius if the master leaks mid-month.
func TestMonthlySessionSecretDifferentAcrossMonths(t *testing.T) {
	master := []byte("master-secret-1234567890")
	apr := monthlySessionSecret(master, "2026-04")
	may := monthlySessionSecret(master, "2026-05")
	if bytes.Equal(apr, may) {
		t.Error("April and May secrets must differ")
	}
}

// * TestMonthlySessionSecretStableWithinMonth verifies determinism for the same
// * month string — required so salt derivation stays consistent across server
// * restarts within a month.
func TestMonthlySessionSecretStableWithinMonth(t *testing.T) {
	master := []byte("master-secret-1234567890")
	a := monthlySessionSecret(master, "2026-04")
	b := monthlySessionSecret(master, "2026-04")
	if !bytes.Equal(a, b) {
		t.Error("same-month (April) secrets must match")
	}
}

// * TestMonthlySessionSecretDifferentAcrossYears guards against a MM-only format
// * collision (year must participate in the derivation).
func TestMonthlySessionSecretDifferentAcrossYears(t *testing.T) {
	master := []byte("master-secret-1234567890")
	apr2026 := monthlySessionSecret(master, "2026-04")
	apr2027 := monthlySessionSecret(master, "2027-04")
	if bytes.Equal(apr2026, apr2027) {
		t.Error("April 2026 and April 2027 secrets must differ (year must be in derivation)")
	}
}

// * TestSiteIdentityLocationResolvesTheSiteTimezone pins the salt's day-boundary
// * source: the SITE's zone when valid, UTC when empty or garbage. If this ever
// * returns UTC for a real zone, identity salting has silently regressed to the
// * pre-D5 UTC basis.
func TestSiteIdentityLocationResolvesTheSiteTimezone(t *testing.T) {
	if got := siteIdentityLocation(&database.Site{Timezone: "Pacific/Kiritimati"}); got.String() != "Pacific/Kiritimati" {
		t.Errorf("valid zone must resolve to itself, got %s", got)
	}
	if got := siteIdentityLocation(&database.Site{Timezone: ""}); got.String() != "UTC" {
		t.Errorf("empty zone must fall back to UTC, got %s", got)
	}
	if got := siteIdentityLocation(&database.Site{Timezone: "Not/AZone"}); got.String() != "UTC" {
		t.Errorf("invalid zone must fall back to UTC, got %s", got)
	}
}

// * TestCreateEventHandler_StoresBothIdentities pins the INGEST WIRING for the 163
// * visitor identity — the unit tests above prove computeIdentity works, but nothing
// * else proves the handler actually assigns its output to the persisted Event. A
// * mutation dropping `VisitorID: &visitorID` from the struct literal would pass
// * every other test in the repo and silently ship NULL visitor_ids forever.
func TestCreateEventHandler_StoresBothIdentities(t *testing.T) {
	withLegacyIdentity(t)
	gin.SetMode(gin.TestMode)
	SetSessionSecret("test-master-secret-abcdefghij")
	site := &database.Site{
		ID: "site-1", Domain: "example.com", UserID: "u1",
		CollectPagePaths: true, CollectGeoData: "none", Timezone: "Europe/Brussels",
	}
	var got []*database.Event
	db := &mockEventStore{
		getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) { return site, nil },
		createEvent:     func(ctx context.Context, event *database.Event) error { got = append(got, event); return nil },
	}
	router := gin.New()
	router.Use(StoreClientIPMiddleware())
	router.POST("/events", CreateEventHandler(db, nil, nil, nil, nil, nil, nil, nil))

	send := func(ip, ua string) {
		t.Helper()
		body := `{"domain":"example.com","url":"https://example.com/"}`
		req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://example.com")
		req.Header.Set("User-Agent", ua)
		req.Header.Set("X-Forwarded-For", ip)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusAccepted {
			t.Fatalf("ingest returned %d: %s", w.Code, w.Body.String())
		}
	}
	send("203.0.113.7", "Mozilla/5.0")
	send("203.0.113.7", "Mozilla/5.0")
	send("203.0.113.99", "Mozilla/5.0")

	if len(got) != 3 {
		t.Fatalf("stored %d events, want 3", len(got))
	}
	for i, e := range got {
		if e.VisitorID == nil || len(*e.VisitorID) != 32 {
			t.Fatalf("event %d: visitor_id must be a 32-hex-char hash, got %v", i, e.VisitorID)
		}
		if *e.VisitorID == e.SessionID {
			t.Errorf("event %d: visitor_id must not equal session_id", i)
		}
	}
	if got[0].SessionID != got[1].SessionID || *got[0].VisitorID != *got[1].VisitorID {
		t.Error("same IP+UA on the same day must produce the same session AND visitor hashes")
	}
	if got[2].SessionID == got[0].SessionID || *got[2].VisitorID == *got[0].VisitorID {
		t.Error("a different IP must produce different session AND visitor hashes")
	}
}

// * TestComputeIdentityStableWithinDay confirms both hashes are deterministic for
// * the same visitor within the same site-local day — required for daily unique
// * counts (session) and range dedup (visitor) to work at all.
func TestComputeIdentityStableWithinDay(t *testing.T) {
	withLegacyIdentity(t)
	SetSessionSecret("test-master-secret-abcdefghij")
	s1, v1 := computeIdentity(context.Background(), "site-1", "ciphera.net", "192.168.1.1", "Mozilla/5.0", time.UTC, 0)
	s2, v2 := computeIdentity(context.Background(), "site-1", "ciphera.net", "192.168.1.1", "Mozilla/5.0", time.UTC, 0)
	if s1 != s2 {
		t.Errorf("same visitor same day should produce same session hash: %q vs %q", s1, s2)
	}
	if v1 != v2 {
		t.Errorf("same visitor same month should produce same visitor hash: %q vs %q", v1, v2)
	}
}

// * TestComputeIdentityVisitorAndSessionAreUnrelated pins the domain separation:
// * the visitor hash must never equal the session hash for the same inputs (the
// * "visitor:v1" HMAC branch vs the date branch). If these ever collided, the
// * monthly identity would silently inherit daily semantics or vice versa.
func TestComputeIdentityVisitorAndSessionAreUnrelated(t *testing.T) {
	withLegacyIdentity(t)
	SetSessionSecret("test-master-secret-abcdefghij")
	s, v := computeIdentity(context.Background(), "site-1", "ciphera.net", "192.168.1.1", "Mozilla/5.0", time.UTC, 0)
	if s == v {
		t.Error("session and visitor hashes must differ for the same inputs")
	}
	if len(s) != 32 || len(v) != 32 {
		t.Errorf("both hashes must keep the 32-hex-char shape: len(s)=%d len(v)=%d", len(s), len(v))
	}
}

// * TestComputeIdentityInputSensitivity: each identity input (domain, IP, UA) must
// * change BOTH hashes — dropping one from either construction would merge distinct
// * people (or distinct sites, breaking cross-site unlinkability).
func TestComputeIdentityInputSensitivity(t *testing.T) {
	withLegacyIdentity(t)
	SetSessionSecret("test-master-secret-abcdefghij")
	baseS, baseV := computeIdentity(context.Background(), "site-1", "ciphera.net", "192.168.1.1", "Mozilla/5.0", time.UTC, 0)
	for name, tc := range map[string][3]string{
		"domain": {"other.net", "192.168.1.1", "Mozilla/5.0"},
		"ip":     {"ciphera.net", "192.168.1.2", "Mozilla/5.0"},
		"ua":     {"ciphera.net", "192.168.1.1", "Mozilla/6.0"},
	} {
		s, v := computeIdentity(context.Background(), "site-1", tc[0], tc[1], tc[2], time.UTC, 0)
		if s == baseS {
			t.Errorf("%s must participate in the session hash", name)
		}
		if v == baseV {
			t.Errorf("%s must participate in the visitor hash", name)
		}
	}
}

// * TestComputeIdentityTimezoneShiftsTheDayBoundary pins the site-local salting
// * (the deferred half of decision D5): two timezones on opposite sides of the
// * current UTC instant's date line must produce different session hashes for the
// * same visitor, because their local DATE differs. The test picks two fixed zones
// * 26 hours apart (UTC-12 and UTC+14) — at any instant, their local dates differ,
// * so this holds without controlling the clock.
func TestComputeIdentityTimezoneShiftsTheDayBoundary(t *testing.T) {
	withLegacyIdentity(t)
	SetSessionSecret("test-master-secret-abcdefghij")
	west := time.FixedZone("W", -12*3600)
	east := time.FixedZone("E", +14*3600)
	sWest, _ := computeIdentity(context.Background(), "site-1", "ciphera.net", "192.168.1.1", "Mozilla/5.0", west, 0)
	sEast, _ := computeIdentity(context.Background(), "site-1", "ciphera.net", "192.168.1.1", "Mozilla/5.0", east, 0)
	if sWest == sEast {
		t.Error("session hash must be salted with the SITE-LOCAL date: zones with different local dates must differ")
	}
}

// TestIngestResponseIsVerdictInvariant is the test that keeps the response oracle closed.
//
// The ingest endpoint used to answer 200 {"status":"ok"} for a quarantined event and
// 202 {"status":"queued","id":…} for a stored one — a different status code AND a different
// body shape. That is a free, instantaneous, unlimited, per-request binary oracle on the whole
// pre-storage decision plane, available to anyone who can POST to the tracker.
//
// It is the most plausible explanation for observations that otherwise require an uncannily
// well-informed adversary: sitting at a detection score of exactly 3 against a floor of 5, at a
// duration-variety ratio of 0.231 against a bar of 0.25, and crossing a five-country bar three
// times in one week and then never again. Those look like measurements, because they were.
//
// Every threshold in the detector is only meaningful while this holds. Without this test the
// oracle is reintroduced by the first person to add a pre-storage rule, and nothing will notice.
func TestIngestResponseIsVerdictInvariant(t *testing.T) {
	gin.SetMode(gin.TestMode)
	lists, err := botfilter.LoadLists("")
	if err != nil {
		t.Fatalf("bot filter lists: %v", err)
	}

	newRouter := func(stored *bool, filterBots bool, domain string) *gin.Engine {
		if domain == "" {
			domain = "example.com"
		}
		site := &database.Site{
			ID: "site-1", Domain: domain, UserID: "u1",
			CollectPagePaths: true, CollectReferrers: true, CollectDeviceInfo: true,
			CollectGeoData: "none", CollectScreenResolution: true, FilterBots: filterBots,
		}
		db := &mockEventStore{
			getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) {
				return site, nil
			},
			createEvent: func(ctx context.Context, event *database.Event) error {
				*stored = true
				return nil
			},
		}
		r := gin.New()
		r.POST("/events", CreateEventHandler(db, nil, nil, nil, nil, nil, nil, nil, WithBotFilter(lists)))
		return r
	}

	// * screen is a NESTED object. Sending flat screen_width/screen_height leaves the
	// * geometry at 0x0, which the previous filter read as automation, and every case was
	// * quarantined: an earlier version of this test compared five identical quarantines while
	// * claiming to compare five different verdicts.
	const geometry = `"screen":{"width":1440,"height":900},"timezone":"Europe/Brussels","language":"en-US"`

	SetTestTrafficDomains([]string{"testtraffic.example"})
	t.Cleanup(func() { SetTestTrafficDomains(nil) })

	cases := []struct {
		name, body, ua string
		domain         string
		filterBots     bool
		headers        map[string]string
	}{
		{
			name: "clean request is stored",
			body: `{"domain":"example.com","url":"https://example.com/page",` + geometry + `}`,
			ua:   "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 Chrome/120 Safari/537.36",
		},
		{
			// * Test traffic is answered exactly like stored traffic. Without this case the
			// * path is unexercised and a regression there is invisible.
			name:       "test traffic is dropped before persistence",
			body:       `{"domain":"testtraffic.example","url":"https://testtraffic.example/page",` + geometry + `}`,
			ua:         "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 Chrome/120 Safari/537.36",
			domain:     "testtraffic.example",
			filterBots: true,
		},
		{
			name:       "clean request is stored with bot filtering off",
			body:       `{"domain":"example.com","url":"https://example.com/page",` + geometry + `}`,
			ua:         "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 Chrome/120 Safari/537.36",
			filterBots: false,
		},
		{
			name:       "declared crawler is filtered at arrival",
			body:       `{"domain":"example.com","url":"https://example.com/page",` + geometry + `}`,
			ua:         "Googlebot/2.1 (+http://www.google.com/bot.html)",
			filterBots: true,
		},
		{
			name:       "spam referrer is filtered at arrival",
			body:       `{"domain":"example.com","url":"https://example.com/page","referrer":"https://01casino-x.ru/x",` + geometry + `}`,
			ua:         "Mozilla/5.0 (Windows NT 10.0) AppleWebKit/537.36 Chrome/120 Safari/537.36",
			filterBots: true,
		},
		{
			name:       "unknown referrer is stored",
			body:       `{"domain":"example.com","url":"https://example.com/page","referrer":"https://never-seen-before.example/x",` + geometry + `}`,
			ua:         "Mozilla/5.0 (Windows NT 10.0) AppleWebKit/537.36 Chrome/120 Safari/537.36",
			filterBots: true,
		},
		{
			// * A browser that sends Do Not Track is left out on every site (05-12-2026). A tracker of 1.13.0 or
			// * later sends nothing from it; an older script or a self-served copy still might, and is answered
			// * exactly like a stored event.
			name:       "a Do Not Track request is dropped on every site",
			body:       `{"domain":"example.com","url":"https://example.com/page",` + geometry + `}`,
			ua:         "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 Chrome/120 Safari/537.36",
			filterBots: true,
			headers:    map[string]string{"DNT": "1"},
		},
		{
			// * A browser that sends Global Privacy Control is counted like any other (05-12-2026).
			name:       "a Global Privacy Control request is stored like any other",
			body:       `{"domain":"example.com","url":"https://example.com/page",` + geometry + `}`,
			ua:         "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 Chrome/120 Safari/537.36",
			filterBots: true,
			headers:    map[string]string{"Sec-GPC": "1"},
		},
		{
			name:       "a square screen on UTC is stored (no request rule reads it)",
			body:       `{"domain":"example.com","url":"https://example.com/page","screen":{"width":1024,"height":1024},"timezone":"UTC"}`,
			ua:         "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 Chrome/120 Safari/537.36",
			filterBots: true,
		},
	}

	type shape struct {
		code     int
		keys     string
		settings string
	}
	shapes := map[string]shape{}
	storedByCase := map[string]bool{}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			origin := "https://example.com"
			if tc.domain != "" {
				origin = "https://" + tc.domain
			}
			req.Header.Set("Origin", origin)
			req.Header.Set("User-Agent", tc.ua)
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			w := httptest.NewRecorder()
			var stored bool
			newRouter(&stored, tc.filterBots, tc.domain).ServeHTTP(w, req)
			storedByCase[tc.name] = stored

			var resp map[string]interface{}
			if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
				t.Fatalf("decode: %v (body %q)", err, w.Body.String())
			}
			keys := make([]string, 0, len(resp))
			for k := range resp {
				keys = append(keys, k)
			}
			sort.Strings(keys)

			if resp["id"] == nil || resp["id"] == "" {
				t.Errorf("every verdict must return an event id; got %v", resp)
			}

			// * Pin the ABSOLUTE contract, not just mutual agreement. Asserting only that
			// * the verdicts match each other is not enough: both sides can move together —
			// * the sync and async write paths can drift back apart, or a future edit can
			// * change every branch at once — and a test of mutual equality would stay green
			// * through it. This says exactly what the wire format is.
			if w.Code != http.StatusAccepted {
				t.Errorf("expected 202, got %d", w.Code)
			}
			if got := strings.Join(keys, ","); got != "c,id,status" {
				t.Errorf("expected exactly the keys c,id,status; got %q", got)
			}
			if resp["status"] != "queued" {
				t.Errorf("expected status queued, got %v", resp["status"])
			}

			// * `c` is the site's settings and must not move with the verdict: same site, same `c`, whatever
			// * ingest decided.
			settingsJSON, _ := json.Marshal(resp["c"])
			shapes[tc.name] = shape{code: w.Code, keys: strings.Join(keys, ","), settings: string(settingsJSON)}
		})
	}

	// * Every verdict must be indistinguishable from every other.
	var first string
	for name, s := range shapes {
		if first == "" {
			first = name
		}
		if s != shapes[first] {
			t.Fatalf("response shape leaks the verdict:\n  %-50s -> %d {%s} c=%s\n  %-50s -> %d {%s} c=%s",
				first, shapes[first].code, shapes[first].keys, shapes[first].settings, name, s.code, s.keys, s.settings)
		}
	}
	if len(shapes) != len(cases) {
		t.Fatalf("expected %d verdicts exercised, got %d", len(cases), len(shapes))
	}

	// * The test would be vacuous if every case took the same path — identical responses
	// * prove nothing when there is only one outcome. Assert the cases genuinely straddle
	// * the decision: at least one event reaches storage and at least one does not.
	var nStored, nDropped int
	for _, ok := range storedByCase {
		if ok {
			nStored++
		} else {
			nDropped++
		}
	}
	if nStored == 0 || nDropped == 0 {
		t.Fatalf("the cases must straddle the store/drop decision or this test proves nothing: stored=%d dropped=%d %v",
			nStored, nDropped, storedByCase)
	}
	t.Logf("verdicts exercised: %d stored, %d dropped", nStored, nDropped)
}

// TestSessionDedupIsIndistinguishable covers the last ingest path that drops an event.
//
// The 100ms same-session dedup is gated on site.FilterBots, which makes it a bot rule — and it
// appeared in no inventory of the detection system, because it dropped traffic with no event
// row, no quarantine row and no reason string anywhere. It was structurally unmeasurable.
//
// Two things are asserted: the drop is real (the second event is not stored), and it is
// invisible (the response is byte-identical to the stored one).
func TestSessionDedupIsIndistinguishable(t *testing.T) {
	gin.SetMode(gin.TestMode)

	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis: %v", err)
	}
	t.Cleanup(mr.Close)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	site := &database.Site{
		ID: "site-1", Domain: "example.com", UserID: "u1",
		CollectPagePaths: true, CollectReferrers: true, CollectDeviceInfo: true,
		CollectGeoData: "none", CollectScreenResolution: true, FilterBots: true,
	}
	var stored int
	db := &mockEventStore{
		getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) { return site, nil },
		createEvent:     func(ctx context.Context, e *database.Event) error { stored++; return nil },
	}
	router := gin.New()
	router.POST("/events", CreateEventHandler(db, nil, ratelimit.NewEventRateLimiter(rdb), nil, nil, nil, nil, nil))

	send := func() *httptest.ResponseRecorder {
		body := `{"domain":"example.com","url":"https://example.com/page","screen":{"width":1440,"height":900},"timezone":"Europe/Brussels","language":"en-US"}`
		req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://example.com")
		req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 Chrome/120 Safari/537.36")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	// * ALIGN TO THE START OF A DEDUP BUCKET BEFORE SENDING, or this test is a coin flip.
	//
	// * The dedup key is `…:<bucket>` where bucket = UnixMilli()/100 — a FIXED 100 ms bucket, not a
	// * sliding window. Two requests dedupe only if they land in the SAME bucket, so a pair
	// * straddling a boundary is stored twice no matter how fast the code is. Measured: this test
	// * failed 1 run in 25 standalone and 1 in 86 running the whole package, which is exactly the
	// * ~2% of the bucket that two round-trips occupy.
	//
	// * ⚠️ THAT SEAM IS A PROPERTY OF PRODUCTION, NOT OF THE TEST. A genuine duplicate that arrives
	// * either side of a 100 ms boundary is not deduped — the same criticism this design makes of
	// * calendar buckets elsewhere ("a coincidence detector with a seam"). It is recorded rather
	// * than fixed here because widening it is a behaviour change on the hottest endpoint in the
	// * system and belongs in its own change with its own measurement.
	for time.Now().UnixMilli()%100 > 20 {
		time.Sleep(time.Millisecond)
	}

	first, second := send(), send()

	if stored != 1 {
		t.Fatalf("the second event must be deduped before the INSERT: stored=%d, want 1 "+
			"(if this is intermittent, the pair straddled a 100 ms dedup bucket boundary)", stored)
	}

	shape := func(w *httptest.ResponseRecorder) (int, []string) {
		var resp map[string]interface{}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v (%s)", err, w.Body.String())
		}
		keys := make([]string, 0, len(resp))
		for k := range resp {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if resp["status"] != "queued" {
			t.Errorf("expected status queued, got %v", resp["status"])
		}
		if resp["id"] == nil || resp["id"] == "" {
			t.Error("every response must carry an event id, including a deduped one")
		}
		return w.Code, keys
	}

	c1, k1 := shape(first)
	c2, k2 := shape(second)
	if c1 != c2 || strings.Join(k1, ",") != strings.Join(k2, ",") {
		t.Fatalf("the dedup drop is distinguishable from a stored event: %d %v vs %d %v", c1, k1, c2, k2)
	}
	if c1 != http.StatusAccepted {
		t.Fatalf("expected 202, got %d", c1)
	}
}
