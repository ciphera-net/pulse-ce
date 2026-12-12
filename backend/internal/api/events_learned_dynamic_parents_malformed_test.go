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

// TestCreateEventHandler_MalformedLearnedDynamicParents_StillStoresEvent pins the ingest half of
// PULSE-128 adversarial review finding #5. database.Site.ParsedLearnedDynamicParents already
// degrades to nil on an unmarshal error (see internal/database's own unit test for that half);
// this proves ingest actually relies on that fallback rather than the request failing whenever a
// site's learned_dynamic_parents column is corrupt.
func TestCreateEventHandler_MalformedLearnedDynamicParents_StillStoresEvent(t *testing.T) {
	gin.SetMode(gin.TestMode)
	site := &database.Site{
		ID: "site-1", Domain: "example.com", UserID: "u1",
		CollectPagePaths: true, CollectReferrers: false, CollectDeviceInfo: false,
		CollectGeoData: "none", CollectScreenResolution: false, FilterBots: false,
		AutoGroupDynamicPaths: true,
		// * Not valid JSON for []pagerules.LearnedDynamicParent by any reading of it.
		LearnedDynamicParents: json.RawMessage(`{not valid json`),
	}
	createCalls := 0
	var stored *database.Event
	db := &mockEventStore{
		getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) {
			return site, nil
		},
		createEvent: func(ctx context.Context, event *database.Event) error {
			createCalls++
			stored = event
			return nil
		},
	}
	router := gin.New()
	router.POST("/events", CreateEventHandler(db, nil, nil, nil, nil, nil, nil, nil))

	body := `{"domain":"example.com","url":"https://example.com/pricing"}`
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://example.com")
	req.Header.Set("User-Agent", "Mozilla/5.0")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assertUniformIngestResponse(t, w, "malformed learned_dynamic_parents")
	if createCalls != 1 {
		t.Fatalf("malformed learned_dynamic_parents: CreateEvent called %d times, want 1 — "+
			"a corrupted column must not fail ingest", createCalls)
	}
	if stored.Path != "/pricing" {
		t.Errorf("stored path = %q, want %q", stored.Path, "/pricing")
	}
}
