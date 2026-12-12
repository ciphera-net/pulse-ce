package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// * What these pin (16-11-2026). Until then the Origin/Referer check admitted localhost and 127.0.0.1 for EVERY site
// * ("Allow localhost for development"), so a local copy of a website carrying the live tag was counted as the live
// * site's traffic, stored like a direct visit, with nothing afterwards to tell those visits apart. Production now
// * refuses a page on the visitor's own machine like any other address outside the site; only a development server
// * opts in (WithLoopbackOrigins, cmd/server on ENV=development).
// *
// * 🔴 THE MUTATIONS THESE CATCH: deleting the option check (the old unconditional admit), defaulting the option to
// * true, and dropping the Referer arm's share of the rule (a browser that sends no Origin on a same-site POST would
// * otherwise still be admitted from localhost through its Referer).
// *
// * Record: an internal note

// postEventWithOptions is postEventWithHeaders (events_origin_gate_test.go) with handler options.
func postEventWithOptions(t *testing.T, headers map[string]string, opts ...EventHandlerOption) (*httptest.ResponseRecorder, int) {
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
	router.POST("/events", CreateEventHandler(db, nil, nil, nil, nil, nil, nil, nil, opts...))

	body := `{"domain":"example.com","url":"https://example.com/p"}`
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w, createCalls
}

var loopbackPageAddresses = []string{
	"http://localhost:3000",
	"http://localhost",
	"https://localhost:5173",
	"http://127.0.0.1:8080",
	"http://LOCALHOST:3000",
}

func TestCreateEventHandler_LoopbackOriginIsRefusedByDefault(t *testing.T) {
	for _, origin := range loopbackPageAddresses {
		t.Run(origin, func(t *testing.T) {
			before := testutil.ToFloat64(metrics.IngestLoopbackOriginRefusals)
			h := proxyShapedHeaders()
			h["Origin"] = origin
			w, createCalls := postEventWithOptions(t, h)

			if w.Code != http.StatusForbidden {
				t.Fatalf("Origin %s: got %d, want 403: a local copy of a website is counted as the live site's "+
					"traffic again (%s)", origin, w.Code, strings.TrimSpace(w.Body.String()))
			}
			if createCalls != 0 {
				t.Errorf("Origin %s: CreateEvent called %d times, want 0", origin, createCalls)
			}
			if got := testutil.ToFloat64(metrics.IngestLoopbackOriginRefusals) - before; got != 1 {
				t.Errorf("Origin %s: loopback refusals counter moved by %v, want 1", origin, got)
			}
		})
	}
}

// * The Referer arm, separately: without it a handler that checks only Origin would satisfy the test above while a
// * browser that suppresses Origin on a same-site POST is still admitted from localhost.
func TestCreateEventHandler_LoopbackRefererAloneIsRefusedByDefault(t *testing.T) {
	h := proxyShapedHeaders()
	h["Referer"] = "http://localhost:3000/some/page"
	w, createCalls := postEventWithOptions(t, h)

	if w.Code != http.StatusForbidden {
		t.Fatalf("localhost Referer with no Origin: got %d, want 403 (%s)", w.Code, strings.TrimSpace(w.Body.String()))
	}
	if createCalls != 0 {
		t.Errorf("localhost Referer: CreateEvent called %d times, want 0", createCalls)
	}
}

// * A development server still admits them, through both arms; an explicit false behaves as the default.
func TestCreateEventHandler_LoopbackAdmittedOnlyWithTheDevelopmentOption(t *testing.T) {
	for _, tc := range []struct {
		name    string
		header  string
		value   string
		allow   bool
		want403 bool
	}{
		{"origin, development", "Origin", "http://localhost:3000", true, false},
		{"referer, development", "Referer", "http://127.0.0.1:8080/p", true, false},
		{"origin, explicit production", "Origin", "http://localhost:3000", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := proxyShapedHeaders()
			h[tc.header] = tc.value
			w, createCalls := postEventWithOptions(t, h, WithLoopbackOrigins(tc.allow))

			if got403 := w.Code == http.StatusForbidden; got403 != tc.want403 {
				t.Fatalf("%s %s with WithLoopbackOrigins(%v): got %d, want 403 = %v (%s)",
					tc.header, tc.value, tc.allow, w.Code, tc.want403, strings.TrimSpace(w.Body.String()))
			}
			wantCreates := 1
			if tc.want403 {
				wantCreates = 0
			}
			if createCalls != wantCreates {
				t.Errorf("CreateEvent called %d times, want %d", createCalls, wantCreates)
			}
		})
	}
}

// * Controls. Without them the 403s above could come from a broken fixture: the site's own address and its
// * subdomains are still admitted by default, and a foreign address is refused without moving the loopback counter.
func TestCreateEventHandler_SiteAddressesUnaffectedByTheLoopbackRule(t *testing.T) {
	for _, origin := range []string{"https://example.com", "https://shop.example.com"} {
		t.Run(origin, func(t *testing.T) {
			before := testutil.ToFloat64(metrics.IngestLoopbackOriginRefusals)
			h := proxyShapedHeaders()
			h["Origin"] = origin
			w, createCalls := postEventWithOptions(t, h)

			if w.Code == http.StatusForbidden {
				t.Fatalf("site address %s was refused: the fixture or the rule is broken (%s)", origin, strings.TrimSpace(w.Body.String()))
			}
			if createCalls != 1 {
				t.Errorf("site address %s: CreateEvent called %d times, want 1", origin, createCalls)
			}
			if got := testutil.ToFloat64(metrics.IngestLoopbackOriginRefusals) - before; got != 0 {
				t.Errorf("site address %s moved the loopback refusals counter by %v, want 0", origin, got)
			}
		})
	}

	before := testutil.ToFloat64(metrics.IngestLoopbackOriginRefusals)
	h := proxyShapedHeaders()
	h["Origin"] = "https://elsewhere.example"
	w, _ := postEventWithOptions(t, h)
	if w.Code != http.StatusForbidden {
		t.Fatalf("foreign address: got %d, want 403", w.Code)
	}
	if got := testutil.ToFloat64(metrics.IngestLoopbackOriginRefusals) - before; got != 0 {
		t.Errorf("foreign (non-loopback) refusal moved the loopback counter by %v, want 0", got)
	}
}
