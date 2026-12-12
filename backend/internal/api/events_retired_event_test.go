package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

// * Frustration tracking (rage/dead clicks) and interaction tracking (copy/print/video) were
// * withdrawn — see an internal note These tests pin
// * the only mechanism that actually ENDS that collection.
// *
// * Withdrawing a script does not un-deploy it. With proxy mode on, the WordPress plugin writes a
// * copy of the add-on into the customer's own wp-content, where no CDN deletion or edge purge can
// * reach it; the plugin update that removes it lands on the customer's schedule, not ours. So the
// * senders outlive the feature, and the server has to refuse the data.
// *
// * The assertions here are on the ABSENCE OF A ROW, never on the status code. The ingest endpoint
// * answers 202 on every path by design — a test asserting 202 would pass against a completely
// * unchanged handler and prove nothing.

func retiredEventTestSite() *database.Site {
	return &database.Site{
		ID: "site-1", Domain: "example.com", UserID: "u1",
		CollectPagePaths: true, CollectReferrers: false, CollectDeviceInfo: false,
		CollectGeoData: "none", CollectScreenResolution: false, FilterBots: false,
	}
}

// postEvent drives the handler and reports whether a row was written.
func postEvent(t *testing.T, body, origin string) (*httptest.ResponseRecorder, int) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	site := retiredEventTestSite()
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

	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", origin)
	req.Header.Set("User-Agent", "Mozilla/5.0")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w, createCalls
}

// wantRetired is the seven names withdrawn by
// an internal note
//
// Written out by hand, deliberately. An earlier version of this file ranged over
// retiredEventNames itself, which made the expectation set identical to the implementation set —
// so the suite could only confirm the handler agreed with itself about WHICH names are retired.
// Mutation proved the hole: adding "checkout_start" to retiredEventNames left the whole package
// green while the handler silently discarded a live customer conversion event, and deleting
// "video_pause" or "content_copy" was equally invisible.
var wantRetired = []string{
	"rage_click", "dead_click",
	"content_copy", "content_print",
	"video_play", "video_pause", "video_complete",
}

// * The list itself is a contract, asserted in BOTH directions.
// *
// * A missing name means self-hosted wp-content copies resume feeding Cerberus scoring and the
// * 90-day population stream. An EXTRA name is worse and quieter: a live customer event silently
// * discarded at ingest, with a uniform 202 that tells them nothing is wrong.
func TestRetiredEventNames_MatchesTheWithdrawnList(t *testing.T) {
	want := make(map[string]struct{}, len(wantRetired))
	for _, n := range wantRetired {
		want[n] = struct{}{}
		if _, ok := retiredEventNames[n]; !ok {
			t.Errorf("%q is missing from retiredEventNames — a withdrawn script event is being "+
				"accepted again, and stale self-hosted senders will resume feeding it into "+
				"Cerberus scoring and the 90-day population stream", n)
		}
	}
	for n := range retiredEventNames {
		if _, ok := want[n]; !ok {
			t.Errorf("%q was added to retiredEventNames but is not a withdrawn script event — "+
				"a live customer event is now being silently discarded at ingest behind a 202", n)
		}
	}
}

// * Every retired name must be dropped before persistence. Driven from wantRetired, not from the
// * subject's own map, so each subtest's expectation is independent of the implementation.
func TestCreateEventHandler_RetiredEventNames_DropBeforeInsert(t *testing.T) {
	for _, name := range wantRetired {
		t.Run(name, func(t *testing.T) {
			body := `{"domain":"example.com","url":"https://example.com/p","name":"` + name + `"}`
			w, createCalls := postEvent(t, body, "https://example.com")

			if createCalls != 0 {
				t.Errorf("%s: CreateEvent called %d times, want 0 — a retired event must never "+
					"reach the INSERT; collection has been withdrawn", name, createCalls)
			}
			// * Same body as a stored event. The drop must not be readable off the response,
			// * or the endpoint becomes an oracle for which names we still accept.
			assertUniformIngestResponse(t, w, name)
		})
	}
}

// * The positive control. Without it, "CreateEvent was not called" would also pass if the handler
// * had stopped storing anything at all — which is the failure mode that makes a negative-only
// * test worthless.
func TestCreateEventHandler_LiveCustomEvent_StillStores(t *testing.T) {
	body := `{"domain":"example.com","url":"https://example.com/p","name":"signup"}`
	w, createCalls := postEvent(t, body, "https://example.com")

	if createCalls != 1 {
		t.Fatalf("live custom event: CreateEvent called %d times, want 1 — the retired-name "+
			"drop must not have swallowed ordinary custom events", createCalls)
	}
	assertUniformIngestResponse(t, w, "live custom event")
}

// * The match is exact, on the whole lowercased name. These near-misses are the shapes a
// * substring or prefix test would wrongly swallow, and each one is a real event a customer is
// * entitled to send: "rage_click_survey" is a perfectly good custom event name.
func TestCreateEventHandler_RetiredNameNearMisses_StillStore(t *testing.T) {
	for _, name := range []string{
		"rage_clicks",
		"rage_click_survey",
		"my_rage_click",
		"video_playlist",
		"content_copywriting",
		"dead_clicks_report",
	} {
		t.Run(name, func(t *testing.T) {
			body := `{"domain":"example.com","url":"https://example.com/p","name":"` + name + `"}`
			_, createCalls := postEvent(t, body, "https://example.com")
			if createCalls != 1 {
				t.Errorf("%s: CreateEvent called %d times, want 1 — the retired-name check must "+
					"match the whole name exactly, not as a prefix or substring", name, createCalls)
			}
		})
	}
}

// * A pageview carries no name and must be entirely unaffected. It is the overwhelming majority of
// * ingest, so it gets its own guard rather than riding on the custom-event control above.
func TestCreateEventHandler_Pageview_Unaffected(t *testing.T) {
	body := `{"domain":"example.com","url":"https://example.com/pricing"}`
	_, createCalls := postEvent(t, body, "https://example.com")
	if createCalls != 1 {
		t.Fatalf("pageview: CreateEvent called %d times, want 1", createCalls)
	}
}

// * An ORDERING detector, on the collaborators themselves.
// *
// * The drop must happen before the bot filter, auto-verify, the hard ceiling and the rate limits: a withdrawn
// * signal must not be judged, verify a site, consume billed quota or spend rate budget. Until 12-12-2026 this was
// * read off the Origin check, which stood below all of them: a retired event that still answered 202 from a foreign
// * page had been dropped above it. The address check now answers FIRST (a page the site does not admit is refused
// * before anything is spent for the site, R92), so the proxy is gone and each collaborator is observed instead,
// * through the same rig the demo site's fence is proven with: from the site's own page, a retired name is answered
// * like a stored event, recorded as a retired_event drop, and reaches none of them.
// *
// * MUTATION CHECK: move the drop below auto-verify, the ceiling, the rate limit or the bot filter and the matching
// * observation goes red.
func TestCreateEventHandler_RetiredEvent_DropsAboveVerifyLimitsAndTheBotFilter(t *testing.T) {
	r := newIngestFenceRig(t, ingestFenceSite(ingestFenceOrdinaryID, ingestFenceOrdinaryDomain, false), true)
	seen := r.send(ingestFenceSend{body: map[string]any{"name": "rage_click"}})

	assertUniformIngestResponse(t, seen.w, "a retired event from the site's own page")
	if want := ingestFenceOrdinaryID + "/retired_event"; len(seen.drops) != 1 || seen.drops[0] != want {
		t.Errorf("drops %v, want exactly [%s]", seen.drops, want)
	}
	for _, c := range []struct {
		what string
		saw  bool
	}{
		{fmt.Sprintf("an event was handed to a write path (%d)", seen.events), seen.events != 0},
		{fmt.Sprintf("the bot filter judged it (%d time(s))", seen.botChecks), seen.botChecks != 0},
		{fmt.Sprintf("auto-verify marked the site verified (%d call(s))", seen.verifies), seen.verifies != 0},
		{"the hard-ceiling flag was read", ingestFenceSawCommand(seen.redis, "pulse:org_over_hard_limit:")},
		{"the per-site rate limiter was asked", ingestFenceSawCommand(seen.redis, "pulse:events:site:")},
		{"auto-verify's Redis dedup was asked", ingestFenceSawCommand(seen.redis, "pulse:verify:")},
	} {
		if c.saw {
			t.Errorf("a retired event: %s; the drop sits below that step", c.what)
		}
	}
}

// * A mismatched Origin is refused, whatever the event's name: the live custom event here, and a retired one
// * (TestARefusedPageNeitherVerifiesTheSiteNorSpendsItsLimits).
func TestCreateEventHandler_LiveEvent_MismatchedOriginStillRejected(t *testing.T) {
	body := `{"domain":"example.com","url":"https://example.com/p","name":"signup"}`
	w, createCalls := postEvent(t, body, "https://attacker.example.net")

	if w.Code != http.StatusForbidden {
		t.Fatalf("live event with mismatched Origin: got %d, want 403", w.Code)
	}
	if createCalls != 0 {
		t.Errorf("rejected origin: CreateEvent called %d times, want 0", createCalls)
	}
}

// * The drop path mints its id through the same resolveEventID as the main flow, so a client
// * idempotency key is echoed back identically either way. If the two drifted, a caller could tell
// * a dropped event from a stored one by whether their key came back.
func TestCreateEventHandler_RetiredEvent_EchoesIdempotencyKey(t *testing.T) {
	const key = "3f2504e0-4f89-11d3-9a0c-0305e82c3301"
	retired := `{"domain":"example.com","url":"https://example.com/p","name":"dead_click","idempotency_key":"` + key + `"}`
	live := `{"domain":"example.com","url":"https://example.com/p","name":"signup","idempotency_key":"` + key + `"}`

	wRetired, retiredCalls := postEvent(t, retired, "https://example.com")
	wLive, liveCalls := postEvent(t, live, "https://example.com")

	if retiredCalls != 0 || liveCalls != 1 {
		t.Fatalf("setup wrong: retired stored %d (want 0), live stored %d (want 1)", retiredCalls, liveCalls)
	}
	if got := wRetired.Body.String(); got != wLive.Body.String() {
		t.Errorf("dropped and stored responses differ, making the endpoint an oracle:\n"+
			"  retired: %s\n  live:    %s", got, wLive.Body.String())
	}
	if !strings.Contains(wRetired.Body.String(), key) {
		t.Errorf("retired-event response did not echo the idempotency key: %s", wRetired.Body.String())
	}
}
