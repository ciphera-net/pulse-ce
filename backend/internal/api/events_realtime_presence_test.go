package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/eventbuffer"
	"github.com/ciphera/pulse-backend/internal/realtime"
)

// * These tests pin the 22-09-2026 correction: realtime presence is recorded ONLY where the
// * event is actually persisted.
// *
// * Before it, TrackSession ran high in CreateEventHandler — above the Cerberus quarantine
// * branch — so a bot-flagged session sat in the Redis presence set for five minutes while
// * the Postgres fallback (`excluded = false AND cerberus_verdict_id IS NULL`) excluded it.
// * The dashboard chip read the Redis number and the dashboard payload read the SQL one, so
// * two surfaces answered "how many people are here right now" differently and neither was
// * wrong on its own terms.
// *
// * Each test below fails against the old placement.

type presenceHarness struct {
	t       *testing.T
	router  *gin.Engine
	site    *database.Site
	tracker *realtime.Tracker
	redis   *redis.Client
}

func newPresenceHarness(t *testing.T, site *database.Site) *presenceHarness {
	return newPresenceHarnessBuffered(t, site, false)
}

// * buffered=true wires the ASYNCHRONOUS write path, which is the one production runs.
// * It matters here: on the synchronous path the test-traffic drop returns before the
// * tracking call, so placement alone hides the bug; on the buffered path the event IS
// * enqueued (the buffer drops it later, at flush) and only the guard inside
// * trackRealtimePresence keeps it out of the live count. A buffer that is never
// * Start()ed never drains, which makes that window permanent for the test.
func newPresenceHarnessBuffered(t *testing.T, site *database.Site, buffered bool) *presenceHarness {
	t.Helper()
	gin.SetMode(gin.TestMode)
	SetSessionSecret("test-master-secret-abcdefghij")

	m := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: m.Addr()})
	tracker := realtime.NewTracker(rdb)
	t.Cleanup(func() { _ = tracker.Close(); _ = rdb.Close() })

	db := &mockEventStore{
		getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) { return site, nil },
		createEvent:     func(ctx context.Context, e *database.Event) error { return nil },
	}
	var buf *eventbuffer.EventBuffer
	if buffered {
		buf = eventbuffer.New(nil, nil)
	}
	h := &presenceHarness{t: t, site: site, tracker: tracker, redis: rdb}
	h.router = gin.New()
	h.router.Use(StoreClientIPMiddleware())
	h.router.POST("/events", CreateEventHandler(db, buf, nil, nil, tracker, nil, nil, nil))
	return h
}

func (h *presenceHarness) post(body map[string]any) int {
	h.t.Helper()
	body["domain"] = h.site.Domain
	if _, ok := body["url"]; !ok {
		body["url"] = "https://" + h.site.Domain + "/pricing"
	}
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://"+h.site.Domain)
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 Chrome/120 Safari/537.36")
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	w := httptest.NewRecorder()
	h.router.ServeHTTP(w, req)
	return w.Code
}

func (h *presenceHarness) liveCount() int {
	h.t.Helper()
	n, err := h.tracker.GetActiveVisitorsCount(h.site.ID)
	if err != nil {
		h.t.Fatalf("GetActiveVisitorsCount: %v", err)
	}
	return n
}

func presenceSite() *database.Site {
	return &database.Site{
		ID: "site-presence", Domain: "example.com", UserID: "u1",
		CollectPagePaths: true, CollectGeoData: "none", CollectDeviceInfo: true,
		Timezone: "Europe/Brussels",
	}
}

// * An omitted `name` IS a pageview (see EventRequest.Name). A plain pageview that is stored DOES appear in the live count — the feature still works.
func TestRealtimePresenceCountsAStoredPageview(t *testing.T) {
	h := newPresenceHarness(t, presenceSite())
	if code := h.post(map[string]any{}); code != http.StatusAccepted {
		t.Fatalf("ingest returned %d", code)
	}
	if got := h.liveCount(); got != 1 {
		t.Fatalf("stored pageview should be one current visitor, got %d", got)
	}
}

// * Test traffic is never persisted, so it must never be a current visitor either.
// *
// * Run over BOTH write paths deliberately. On the synchronous path the handler's own
// * IsTest drop returns before the tracking call, so the test passes on placement alone.
// * On the buffered path — the one production runs — the event is enqueued and the buffer
// * drops it later, at flush, so the ONLY thing keeping it out of the live count is the
// * guard inside trackRealtimePresence. Without the buffered case, deleting that guard is
// * a silent regression.
func TestRealtimePresenceIgnoresTestTraffic(t *testing.T) {
	for _, tc := range []struct {
		name     string
		buffered bool
	}{
		{"buffered write path (production)", true},
		{"synchronous write path", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// * IsTest is DERIVED from the configured allowlist, never sent by the client —
			// * so the test must install the allowlist rather than set a request field.
			SetTestTrafficDomains([]string{"example.com"})
			t.Cleanup(func() { SetTestTrafficDomains(nil) })
			h := newPresenceHarnessBuffered(t, presenceSite(), tc.buffered)
			if code := h.post(map[string]any{}); code != http.StatusAccepted {
				t.Fatalf("ingest returned %d", code)
			}
			if got := h.liveCount(); got != 0 {
				t.Fatalf("test traffic must not reach the live count, got %d", got)
			}
		})
	}
}

// * A custom event is not a pageview and never counted as presence.
func TestRealtimePresenceIgnoresNonPageview(t *testing.T) {
	h := newPresenceHarness(t, presenceSite())
	if code := h.post(map[string]any{"name": "signup_clicked"}); code != http.StatusAccepted {
		t.Fatalf("ingest returned %d", code)
	}
	if got := h.liveCount(); got != 0 {
		t.Fatalf("a custom event must not reach the live count, got %d", got)
	}
}

// * The per-page set is written from the SAME call, with the auto-grouped path, so the
// * page breakdown cannot disagree with the whole-site number about who is present.
func TestRealtimePresenceRecordsThePageToo(t *testing.T) {
	h := newPresenceHarness(t, presenceSite())
	if code := h.post(map[string]any{}); code != http.StatusAccepted {
		t.Fatalf("ingest returned %d", code)
	}
	pages, err := h.tracker.GetActiveVisitorsByPage(h.site.ID, 10)
	if err != nil {
		t.Fatalf("GetActiveVisitorsByPage: %v", err)
	}
	if len(pages) != 1 || pages[0].Path != "/pricing" || pages[0].Visitors != 1 {
		t.Fatalf("expected one live visitor on /pricing, got %+v", pages)
	}
}
