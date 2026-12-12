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

// * These two tests pin the mechanism behind a question that cost a production
// * investigation: `SELECT COUNT(*) FROM events WHERE excluded` returns 0 and always
// * has, on every row ever written.
// *
// * That is CORRECT, and this file is the executable statement of why. An `exclude`
// * page rule is enforced at INGEST by not writing a row at all: the handler answers
// * 202 and returns before the database.Event is even constructed
// * (internal/api/events.go, the pagerules.ActionExclude branch). No INSERT happens,
// * so there is nothing for `excluded = true` to be true OF. Nothing on the write
// * path — not this branch, not the test-traffic allowlist (Event.IsTest is
// * `db:"-"` and drops the event in the buffer), not the 404 synthesiser — ever
// * assigns Event.Excluded. The column has exactly one writer in the whole tree:
// * internal/pagerules/reprocess.go, which sets it RETROACTIVELY on rows that
// * already existed when a site's rules changed.
// *
// * So a zero count means "no site has ever had an exclude rule added to it while
// * matching events were already stored", not "the feature is broken". If someone
// * later 'fixes' the ingest path to persist an excluded row instead of dropping it,
// * these tests fail and say so — and they should, because every stats query in
// * internal/database filters `excluded = false`, so such a row would be billed
// * (GetOrgPageviewUsage counts non-excluded pageviews) while being invisible in
// * every dashboard.

// * An exclude page rule must drop the event BEFORE persistence: 202, no INSERT.
func TestCreateEventHandler_ExcludePageRule_DropsBeforeInsert(t *testing.T) {
	gin.SetMode(gin.TestMode)
	site := &database.Site{
		ID: "site-1", Domain: "example.com", UserID: "u1",
		CollectPagePaths: true, CollectReferrers: false, CollectDeviceInfo: false,
		CollectGeoData: "none", CollectScreenResolution: false, FilterBots: false,
		PageRules: json.RawMessage(`[{"type":"exclude","pattern":"/admin/**"}]`),
	}
	createCalls := 0
	db := &mockEventStore{
		getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) {
			return site, nil
		},
		createEvent: func(ctx context.Context, event *database.Event) error {
			createCalls++
			return nil
		},
	}
	router := gin.New()
	router.POST("/events", CreateEventHandler(db, nil, nil, nil, nil, nil, nil, nil))

	body := `{"domain":"example.com","url":"https://example.com/admin/secret"}`
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://example.com")
	req.Header.Set("User-Agent", "Mozilla/5.0")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	// * The request was accepted and deliberately not stored. Neither the status nor the
	// * body may leak which paths a site excludes.
	assertUniformIngestResponse(t, w, "excluded path")
	if createCalls != 0 {
		t.Errorf("excluded path: CreateEvent called %d times, want 0 — "+
			"an exclude rule must drop the event before the INSERT, not persist it with excluded=true",
			createCalls)
	}
}

// * The positive control for the test above. Without it, "CreateEvent was not
// * called" would also pass if the handler had stopped storing anything at all.
// * It additionally pins the other half of the finding: an event that IS stored is
// * stored with Excluded == false, because no ingest path ever sets it true.
func TestCreateEventHandler_NonMatchingPath_StoresWithExcludedFalse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	site := &database.Site{
		ID: "site-1", Domain: "example.com", UserID: "u1",
		CollectPagePaths: true, CollectReferrers: false, CollectDeviceInfo: false,
		CollectGeoData: "none", CollectScreenResolution: false, FilterBots: false,
		PageRules: json.RawMessage(`[{"type":"exclude","pattern":"/admin/**"}]`),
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

	// * Deliberately the SAME status as the excluded path above. A caller must not be able
	// * to tell from the response whether their event was stored, and this pair is the
	// * clearest demonstration of that: one is excluded by a page rule, one is stored, and
	// * both answer 202 {"status":"queued","id":…}. What differs is a Prometheus counter,
	// * which the caller cannot see.
	assertUniformIngestResponse(t, w, "non-matching path")
	if createCalls != 1 {
		t.Fatalf("non-matching path: CreateEvent called %d times, want 1", createCalls)
	}
	if stored.Path != "/pricing" {
		t.Errorf("stored path = %q, want %q", stored.Path, "/pricing")
	}
	if stored.Excluded {
		t.Errorf("stored event has Excluded = true; no ingest path sets it — " +
			"`excluded` is written only retroactively by internal/pagerules/reprocess.go")
	}
}

// assertUniformIngestResponse pins the ingest wire format: 202 with exactly
// {"id":…,"status":"queued","c":{…}}, `c` being the site's nine script settings (acceptEvent).
//
// Asserting the status code alone is not enough — a body of {"status":"ok"} with no id keeps
// the 202 and still tells the caller their event was dropped. The whole response is the
// contract, so the whole response is asserted.
func assertUniformIngestResponse(t *testing.T, w *httptest.ResponseRecorder, label string) {
	t.Helper()
	if w.Code != http.StatusAccepted {
		t.Fatalf("%s: expected 202, got %d (%s)", label, w.Code, w.Body.String())
	}
	var resp map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("%s: decode response: %v (%s)", label, err, w.Body.String())
	}
	if len(resp) != 3 || resp["status"] != "queued" || resp["id"] == nil || resp["id"] == "" {
		t.Fatalf("%s: response must be exactly {c, id, status:queued}, got %v", label, resp)
	}
	assertScriptSettingsShape(t, resp["c"], label)
}

// assertScriptSettingsShape pins `c` (and GET /script-settings' body): an object of exactly the nine settings the
// tracker reads, every one a JSON boolean.
func assertScriptSettingsShape(t *testing.T, v interface{}, label string) {
	t.Helper()
	m, ok := v.(map[string]interface{})
	if !ok {
		t.Fatalf("%s: settings must be an object, got %T %v", label, v, v)
	}
	want := []string{"clicks", "copy", "downloads", "forms", "interactions", "outbound", "respect_dnt", "respect_gpc", "scroll"}
	if len(m) != len(want) {
		t.Fatalf("%s: settings must carry exactly %v, got %v", label, want, m)
	}
	for _, k := range want {
		if _, isBool := m[k].(bool); !isBool {
			t.Fatalf("%s: settings key %q must be a boolean, got %v", label, k, m)
		}
	}
}
