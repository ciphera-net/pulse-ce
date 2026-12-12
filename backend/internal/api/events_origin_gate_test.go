package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

// * What these pin, and why it is not already covered.
// *
// * events_retired_event_test.go pins a MISMATCHED Origin. These pin an ABSENT one, which is a
// * different branch: CreateEventHandler reads `if reqOrigin != "" { … } else if reqReferer != ""
// * { … }`, so a request carrying neither header never enters either arm and falls through to the
// * 403 on `isSourceValid` still being false. Nothing exercised that fall-through.
// *
// * It is the shape every server-side proxy produces. A browser attaches Origin; a server
// * forwarding that request on the visitor's behalf does not. pulse-wordpress shipped exactly
// * this (proxy mode, on by default until v1.3.0, 16-09-2026) and therefore recorded nothing at
// * all — every forwarded pageview 403'd, and because the tracker takes its event id from the
// * response body, the 403 also gated off every engagement beacon. Measured, not inferred.
// *
// * 🔴 THE MUTATION THIS EXISTS TO CATCH is the obvious-looking repair: an `else { isSourceValid
// * = true }` arm added to admit "trusted server-to-server callers". That leaves the mismatched-
// * Origin test green, so without these the change reads as safe. It is not. A request admitted
// * that way reaches computeIdentity carrying the PROXY's IP — StoreClientIPMiddleware prefers
// * X-Bunny-Client-IP, which the edge overwrites with whoever opened the connection — so every
// * visitor behind one proxy collapses toward a single identity on an IP the datacenter
// * classifier convicts. IPWiperMiddleware then wipes the raw IP and no column records that a
// * row arrived via a proxy, so the damage can never afterwards be found, excluded or recomputed.
// * A visibly empty dashboard is recoverable; silently wrong numbers are not.
// *
// * Record: an internal note
func postEventWithHeaders(t *testing.T, headers map[string]string) (*httptest.ResponseRecorder, int) {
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

	body := `{"domain":"example.com","url":"https://example.com/p"}`
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w, createCalls
}

// * The exact header set pulse-wordpress's Pulse_Proxy::forward_request() sends: Content-Type,
// * X-Forwarded-For, User-Agent. No Origin, no Referer.
func proxyShapedHeaders() map[string]string {
	return map[string]string{
		"Content-Type":    "application/json",
		"X-Forwarded-For": "203.0.113.7",
		"User-Agent":      "Mozilla/5.0",
	}
}

func TestCreateEventHandler_NoOriginOrReferer_IsRejectedAndWritesNothing(t *testing.T) {
	w, createCalls := postEventWithHeaders(t, proxyShapedHeaders())

	if w.Code != http.StatusForbidden {
		t.Fatalf("request with neither Origin nor Referer: got %d, want 403 — a server-side "+
			"proxy can now reach computeIdentity carrying its OWN ip, collapsing every visitor "+
			"behind it into one identity on a datacenter address, unrecoverably (%s)",
			w.Code, strings.TrimSpace(w.Body.String()))
	}
	if createCalls != 0 {
		t.Errorf("rejected request: CreateEvent called %d times, want 0", createCalls)
	}
}

// * Positive control. Without it the 403 above proves nothing: it could equally mean the fixture
// * is broken, or that origin validation rejects everything.
func TestCreateEventHandler_ControlOriginIsAccepted(t *testing.T) {
	h := proxyShapedHeaders()
	h["Origin"] = "https://example.com"
	w, createCalls := postEventWithHeaders(t, h)

	if w.Code == http.StatusForbidden {
		t.Fatalf("control with a matching Origin was also 403 — the fixture, not the missing "+
			"header, is causing the rejection above (%s)", strings.TrimSpace(w.Body.String()))
	}
	if createCalls != 1 {
		t.Errorf("control: CreateEvent called %d times, want 1", createCalls)
	}
}

// * Second control, pinning the `else if` arm specifically. Without this the pair above is
// * satisfied by a handler that only ever looks at Origin, and the Referer fallback could be
// * deleted silently — which would break any browser that suppresses Origin on a same-site POST.
func TestCreateEventHandler_ControlRefererAloneIsAccepted(t *testing.T) {
	h := proxyShapedHeaders()
	h["Referer"] = "https://example.com/some/page"
	w, createCalls := postEventWithHeaders(t, h)

	if w.Code == http.StatusForbidden {
		t.Fatalf("control with Referer and no Origin was 403 — the Referer fallback arm is "+
			"gone (%s)", strings.TrimSpace(w.Body.String()))
	}
	if createCalls != 1 {
		t.Errorf("referer control: CreateEvent called %d times, want 1", createCalls)
	}
}
