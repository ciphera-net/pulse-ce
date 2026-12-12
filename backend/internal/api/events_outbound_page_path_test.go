package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

// * The tracker attaches `page_path` (the page a click happened on) to
// * outbound_link and file_download events as a PROPERTY. The event's own `path`
// * column goes through the site's page rules and auto-grouping before it is
// * stored; the property used to be stored raw. On pulse.ciphera.net's own
// * analytics (auto-grouping on) that put a customer's site id — `/sites/<uuid>`
// * — into the Outbound card's "From page" view while the Pages card showed
// * `/sites/:id` for the same page (08-09-2026). The property must land in the
// * same shape as the path it duplicates.

func postOutbound(t *testing.T, site *database.Site, body string) *database.Event {
	t.Helper()
	gin.SetMode(gin.TestMode)
	var created *database.Event
	db := &mockEventStore{
		getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) { return site, nil },
		createEvent: func(ctx context.Context, event *database.Event) error {
			created = event
			return nil
		},
	}
	router := gin.New()
	router.POST("/events", CreateEventHandler(db, nil, nil, nil, nil, nil, nil, nil))
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://example.com")
	req.Header.Set("User-Agent", "Mozilla/5.0")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", w.Code, w.Body.String())
	}
	if created == nil {
		t.Fatal("CreateEvent was not called")
	}
	return created
}

func TestOutboundPagePath_IsGroupedLikeThePath(t *testing.T) {
	site := &database.Site{
		ID: "site-1", Domain: "example.com", UserID: "u1",
		CollectPagePaths: true, CollectGeoData: "none", AutoGroupDynamicPaths: true,
	}
	const raw = "/sites/41142685-f1df-4a78-a37c-8102937fda09"
	ev := postOutbound(t, site, `{"domain":"example.com","url":"https://example.com`+raw+`","name":"outbound_link","props":{"url":"https://elsewhere.example/x","page_path":"`+raw+`"}}`)
	if ev.Path != "/sites/:id" {
		t.Fatalf("path: want /sites/:id (auto-grouped), got %q", ev.Path)
	}
	if got := ev.Properties["page_path"]; got != ev.Path {
		t.Errorf("page_path property: want the stored path %q, got %q — the raw id leaked through the property", ev.Path, got)
	}
	// The destination is the click's own subject and is untouched.
	if got := ev.Properties["url"]; got != "https://elsewhere.example/x" {
		t.Errorf("url property changed: %q", got)
	}
}

func TestOutboundPagePath_HonoursCollectPagePathsOff(t *testing.T) {
	site := &database.Site{
		ID: "site-1", Domain: "example.com", UserID: "u1",
		CollectPagePaths: false, CollectGeoData: "none",
	}
	ev := postOutbound(t, site, `{"domain":"example.com","url":"https://example.com/private/report","name":"file_download","props":{"url":"https://example.com/files/q3.pdf","page_path":"/private/report"}}`)
	if ev.Path != "/" {
		t.Fatalf("path: want the placeholder / with page paths off, got %q", ev.Path)
	}
	if got := ev.Properties["page_path"]; got != "/" {
		t.Errorf("page_path property: want / (page paths are off), got %q — the real path leaked via the property", got)
	}
}

func TestOutboundPagePath_LeavesOtherEventsAlone(t *testing.T) {
	site := &database.Site{
		ID: "site-1", Domain: "example.com", UserID: "u1",
		CollectPagePaths: true, CollectGeoData: "none", AutoGroupDynamicPaths: true,
	}
	ev := postOutbound(t, site, `{"domain":"example.com","url":"https://example.com/signup","name":"signup_click","props":{"plan":"pro"}}`)
	if got := ev.Properties["plan"]; got != "pro" {
		t.Errorf("unrelated property changed: %q", got)
	}
	if _, has := ev.Properties["page_path"]; has {
		t.Error("a page_path property was invented on an event that never carried one")
	}
}

func TestOutboundPagePath_FollowsAManualGroupRule(t *testing.T) {
	site := &database.Site{
		ID: "site-1", Domain: "example.com", UserID: "u1",
		CollectPagePaths: true, CollectGeoData: "none",
		PageRules: json.RawMessage(`[{"type":"group","pattern":"/products/*","label":"/products/:slug"}]`),
	}
	ev := postOutbound(t, site, `{"domain":"example.com","url":"https://example.com/products/lujaine-top","name":"outbound_link","props":{"url":"https://elsewhere.example/x","page_path":"/products/lujaine-top"}}`)
	if ev.Path != "/products/:slug" {
		t.Fatalf("path: want the group label, got %q", ev.Path)
	}
	if got := ev.Properties["page_path"]; got != "/products/:slug" {
		t.Errorf("page_path property: want the group label, got %q", got)
	}
}
