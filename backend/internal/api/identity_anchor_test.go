package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/eventbuffer"
	"github.com/ciphera/pulse-backend/internal/identityanchor"
)

// anchorHarness is one ingest router over a mock store that remembers every stored
// event and answers anchor lookups from that memory — so a test can send a pageview,
// take the id the server echoed, and send more requests that name it, without a
// database and without knowing anything about how identity is derived.
type anchorHarness struct {
	t      *testing.T
	router *gin.Engine
	site   *database.Site
	stored []*database.Event
	// lookup overrides the memory-backed anchor lookup when set.
	lookup func(id string) (*database.IdentityAnchor, error)
	// cache, when set, is wired into the handler as the identity-anchor cache.
	cache *identityanchor.Cache
	// buffer, when set, makes the handler take the ASYNCHRONOUS write path —
	// the one production actually runs.
	buffer *eventbuffer.EventBuffer
}

func newAnchorHarness(t *testing.T, site *database.Site) *anchorHarness {
	return newAnchorHarnessWithCache(t, site, nil)
}

func newAnchorHarnessWithCache(t *testing.T, site *database.Site, cache *identityanchor.Cache) *anchorHarness {
	return newAnchorHarnessFull(t, site, cache, nil)
}

// newAnchorHarnessFull wires the handler exactly as production does when buf is a
// real buffer: events are ENQUEUED, not written. A buffer that is never Start()ed
// drains to nothing, so the row never reaches the database — which is the
// asynchronous window made permanent, and the reason the race existed.
func newAnchorHarnessFull(t *testing.T, site *database.Site, cache *identityanchor.Cache, buf *eventbuffer.EventBuffer) *anchorHarness {
	t.Helper()
	gin.SetMode(gin.TestMode)
	SetSessionSecret("test-master-secret-abcdefghij")
	h := &anchorHarness{t: t, site: site, cache: cache, buffer: buf}
	db := &mockEventStore{
		getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) { return site, nil },
		createEvent:     func(ctx context.Context, e *database.Event) error { h.stored = append(h.stored, e); return nil },
		getIdentityAnchor: func(ctx context.Context, id string) (*database.IdentityAnchor, error) {
			if h.lookup != nil {
				return h.lookup(id)
			}
			for _, e := range h.stored {
				if e.ID == id {
					return &database.IdentityAnchor{
						SiteID: e.SiteID, SessionID: e.SessionID, VisitorID: e.VisitorID,
						EventName: e.EventName, Timestamp: e.Timestamp, Browser: e.Browser, OS: e.OS,
					}, nil
				}
			}
			return nil, nil
		},
	}
	h.router = gin.New()
	h.router.Use(StoreClientIPMiddleware())
	h.router.POST("/events", CreateEventHandler(db, h.buffer, nil, nil, nil, nil, h.cache, nil))
	return h
}

// send posts one request and returns the id the server echoed.
func (h *anchorHarness) send(ip, ua string, body map[string]any) string {
	h.t.Helper()
	body["domain"] = h.site.Domain
	if _, ok := body["url"]; !ok {
		body["url"] = "https://" + h.site.Domain + "/"
	}
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://"+h.site.Domain)
	req.Header.Set("User-Agent", ua)
	req.Header.Set("X-Forwarded-For", ip)
	w := httptest.NewRecorder()
	h.router.ServeHTTP(w, req)
	if w.Code != http.StatusAccepted {
		h.t.Fatalf("ingest returned %d: %s", w.Code, w.Body.String())
	}
	var resp struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.ID == "" {
		h.t.Fatalf("no id in response: %s", w.Body.String())
	}
	return resp.ID
}

func (h *anchorHarness) last() *database.Event {
	h.t.Helper()
	if len(h.stored) == 0 {
		h.t.Fatal("nothing stored")
	}
	return h.stored[len(h.stored)-1]
}

// drainBuffered returns the events the handler ENQUEUED, in order. Used by the
// buffered-path tests, where nothing is ever written to the store.
func (h *anchorHarness) drainBuffered() []*database.Event {
	h.t.Helper()
	var out []*database.Event
	for {
		e, ok := h.buffer.TryDequeueForTest()
		if !ok {
			return out
		}
		out = append(out, e)
	}
}

func anchorSite() *database.Site {
	return &database.Site{
		ID: "site-anchor", Domain: "example.com", UserID: "u1",
		CollectPagePaths: true, CollectGeoData: "none", CollectDeviceInfo: true,
		Timezone: "Europe/Brussels", IdentityWindowDays: 0,
	}
}

const (
	chromeMac = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/128.0.0.0 Safari/537.36"
	safariMac = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.5 Safari/605.1.15"
	addressA  = "203.0.113.7"
	addressB  = "2001:db8:1:2:aaaa:bbbb:cccc:dddd"
	addressC  = "198.51.100.42"
)

// The defect this exists for, reproduced end to end. Measured on production
// 08-09-2026: one click on a dual-stack laptop produced two beacons in the same
// second on two different addresses, and the visitor list showed two people —
// one of them "1 visit, 0 pages". On 17-09 a customer's Mac collected five
// identities in one day across three networks and its own IPv6 rotation.
//
// 🔴 THE ADDRESS CHANGES BETWEEN THE ANCHOR AND THE FOLLOW-UPS. That is the entire
// test: with the same address these requests would agree with or without an
// anchor, and a green result would prove nothing.
//
// MUTATION CHECK: delete the inheritIdentity call in the handler, or make it
// return its inputs unchanged, and every "inherits" assertion goes red.
func TestIdentityAnchorHoldsAcrossAnAddressChange(t *testing.T) {
	withLegacyIdentity(t)
	h := newAnchorHarness(t, anchorSite())

	anchor := h.send(addressA, chromeMac, map[string]any{})
	first := h.last()
	if first.VisitorID == nil {
		t.Fatal("fixture: the anchor pageview must carry a visitor_id")
	}

	// * A custom event from a DIFFERENT address, naming the anchor.
	h.send(addressB, chromeMac, map[string]any{"name": "outbound_link", "anchor_id": anchor})
	click := h.last()
	if click.SessionID != first.SessionID || *click.VisitorID != *first.VisitorID {
		t.Errorf("custom event from a new address did not inherit: session %s vs %s, visitor %s vs %s",
			click.SessionID, first.SessionID, *click.VisitorID, *first.VisitorID)
	}

	// * A second PAGEVIEW from a third address, naming the anchor: page-to-page continuity.
	h.send(addressC, chromeMac, map[string]any{"anchor_id": anchor})
	second := h.last()
	if second.SessionID != first.SessionID || *second.VisitorID != *first.VisitorID {
		t.Errorf("pageview from a new address did not inherit: session %s vs %s", second.SessionID, first.SessionID)
	}

	// * The control: the same request WITHOUT an anchor is a different visitor today.
	// * If this ever passes without the anchor, the test above is not measuring anything.
	h.send(addressC, chromeMac, map[string]any{})
	control := h.last()
	if control.SessionID == first.SessionID || *control.VisitorID == *first.VisitorID {
		t.Fatal("control failed: a new address without an anchor must derive a new identity, or the anchor assertions are vacuous")
	}
}

// Every refusal falls back to exactly today's derivation. Each case is one guard;
// each must produce an identity that DIFFERS from the anchor's, because the
// address differs — a guard that let the anchor through would make them equal.
func TestIdentityAnchorRefusals(t *testing.T) {
	site := anchorSite()
	otherSite := "site-other"

	cases := []struct {
		name   string
		anchor func(h *anchorHarness, real *database.Event) *database.IdentityAnchor
		ua     string
		want   string // outcome label, for the reader; the assertion is on identity
	}{
		{"another site's pageview", func(h *anchorHarness, r *database.Event) *database.IdentityAnchor {
			return &database.IdentityAnchor{SiteID: otherSite, SessionID: r.SessionID, VisitorID: r.VisitorID, EventName: "pageview", Timestamp: r.Timestamp, Browser: r.Browser, OS: r.OS}
		}, chromeMac, "refused_site"},
		{"a custom event, not a pageview", func(h *anchorHarness, r *database.Event) *database.IdentityAnchor {
			return &database.IdentityAnchor{SiteID: site.ID, SessionID: r.SessionID, VisitorID: r.VisitorID, EventName: "outbound_link", Timestamp: r.Timestamp, Browser: r.Browser, OS: r.OS}
		}, chromeMac, "refused_kind"},
		{"a different browser on the same machine", func(h *anchorHarness, r *database.Event) *database.IdentityAnchor {
			return &database.IdentityAnchor{SiteID: site.ID, SessionID: r.SessionID, VisitorID: r.VisitorID, EventName: "pageview", Timestamp: r.Timestamp, Browser: r.Browser, OS: r.OS}
		}, safariMac, "refused_profile"},
		{"an anchor from 35 days ago", func(h *anchorHarness, r *database.Event) *database.IdentityAnchor {
			return &database.IdentityAnchor{SiteID: site.ID, SessionID: r.SessionID, VisitorID: r.VisitorID, EventName: "pageview", Timestamp: r.Timestamp.Add(-35 * 24 * time.Hour), Browser: r.Browser, OS: r.OS}
		}, chromeMac, "refused_window"},
		{"no such row", func(h *anchorHarness, r *database.Event) *database.IdentityAnchor { return nil }, chromeMac, "not_found"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newAnchorHarness(t, site)
			anchorID := h.send(addressA, chromeMac, map[string]any{})
			real := h.last()
			h.lookup = func(id string) (*database.IdentityAnchor, error) { return tc.anchor(h, real), nil }

			h.send(addressB, tc.ua, map[string]any{"name": "outbound_link", "anchor_id": anchorID})
			got := h.last()
			if got.SessionID == real.SessionID {
				t.Errorf("%s: session was inherited, want refusal (%s)", tc.name, tc.want)
			}
			if got.VisitorID != nil && real.VisitorID != nil && *got.VisitorID == *real.VisitorID {
				t.Errorf("%s: visitor was inherited, want refusal (%s)", tc.name, tc.want)
			}
		})
	}

	t.Run("a malformed anchor_id is ignored, not a 400", func(t *testing.T) {
		h := newAnchorHarness(t, site)
		h.send(addressA, chromeMac, map[string]any{})
		real := h.last()
		h.send(addressB, chromeMac, map[string]any{"name": "outbound_link", "anchor_id": "not-a-uuid"})
		if h.last().SessionID == real.SessionID {
			t.Error("malformed anchor must not inherit")
		}
	})

	t.Run("a lookup error falls back and still ingests", func(t *testing.T) {
		h := newAnchorHarness(t, site)
		anchorID := h.send(addressA, chromeMac, map[string]any{})
		real := h.last()
		h.lookup = func(string) (*database.IdentityAnchor, error) { return nil, errors.New("connection reset") }
		h.send(addressB, chromeMac, map[string]any{"name": "outbound_link", "anchor_id": anchorID})
		if len(h.stored) != 2 {
			t.Fatalf("stored %d events, want 2 — a failed lookup must never cost the event", len(h.stored))
		}
		if h.last().SessionID == real.SessionID {
			t.Error("on lookup error the identity must be the IP-derived one")
		}
	})
}

// The two identities inherit independently, and the boundary between them is the
// site-local day. A tab left open across midnight keeps its VISITOR (the person
// did not change) but starts a new SESSION (the visit unit rotates daily, and
// bounce rate, duration, funnels and Cerberus all key on it).
//
// The visitor expectation is computed from visitorWindowKey rather than assumed,
// so the test is correct on the first of a month too: yesterday may or may not be
// in the same identity window, and the code under test must agree with the key
// either way.
func TestIdentityAnchorSessionRotatesAtMidnightVisitorDoesNot(t *testing.T) {
	withLegacyIdentity(t)
	site := anchorSite()
	h := newAnchorHarness(t, site)
	anchorID := h.send(addressA, chromeMac, map[string]any{})
	real := h.last()

	loc, _ := time.LoadLocation(site.Timezone)
	// The calendar day before, not 24 hours before: on a 25-hour day (the autumn clock
	// change) 24 hours before the last hour is still the same local date, and the session
	// rightly inherits.
	yesterday := time.Now().In(loc).AddDate(0, 0, -1)
	h.lookup = func(string) (*database.IdentityAnchor, error) {
		return &database.IdentityAnchor{SiteID: site.ID, SessionID: real.SessionID, VisitorID: real.VisitorID,
			EventName: "pageview", Timestamp: yesterday, Browser: real.Browser, OS: real.OS}, nil
	}
	h.send(addressB, chromeMac, map[string]any{"anchor_id": anchorID})
	got := h.last()

	if got.SessionID == real.SessionID {
		t.Error("a session must not be inherited across the site-local day boundary")
	}
	sameWindow := visitorWindowKey(time.Now().In(loc), site.IdentityWindowDays) == visitorWindowKey(yesterday, site.IdentityWindowDays)
	if sameWindow && *got.VisitorID != *real.VisitorID {
		t.Error("yesterday is inside this identity window, so the visitor must be inherited")
	}
	if !sameWindow && *got.VisitorID == *real.VisitorID {
		t.Error("yesterday is outside this identity window, so the visitor must be re-derived")
	}
}

// A site that opted out of visitor identity (window = session-only) never writes a
// visitor_id, and an anchor must not smuggle one back in.
func TestIdentityAnchorRespectsSessionOnlySites(t *testing.T) {
	site := anchorSite()
	site.IdentityWindowDays = IdentityWindowSessionOnly
	h := newAnchorHarness(t, site)
	anchorID := h.send(addressA, chromeMac, map[string]any{})
	real := h.last()
	if real.VisitorID != nil {
		t.Fatal("fixture: a session-only site must store no visitor_id")
	}
	v := "deadbeefdeadbeefdeadbeefdeadbeef"
	h.lookup = func(string) (*database.IdentityAnchor, error) {
		return &database.IdentityAnchor{SiteID: site.ID, SessionID: real.SessionID, VisitorID: &v,
			EventName: "pageview", Timestamp: real.Timestamp, Browser: real.Browser, OS: real.OS}, nil
	}
	h.send(addressB, chromeMac, map[string]any{"anchor_id": anchorID})
	got := h.last()
	if got.SessionID != real.SessionID {
		t.Error("the session must still inherit on a session-only site")
	}
	if got.VisitorID != nil {
		t.Errorf("visitor_id = %v, want nil — an anchor must not write a visitor identity the site opted out of", *got.VisitorID)
	}
}

// The profile guard is exactly as strong as the site's own data collection: a site
// that stores no browser/OS compares empty to empty and the guard is a no-op — the
// anchor still needs the right site, kind, window and an unguessable id.
func TestIdentityAnchorProfileGuardFollowsCollectDeviceInfo(t *testing.T) {
	site := anchorSite()
	site.CollectDeviceInfo = false
	h := newAnchorHarness(t, site)
	anchorID := h.send(addressA, chromeMac, map[string]any{})
	real := h.last()
	if real.Browser != nil {
		t.Fatal("fixture: with collect_device_info off the stored browser must be nil")
	}
	// * Same anchor, a DIFFERENT browser: with nothing stored there is nothing to refuse on.
	h.send(addressB, safariMac, map[string]any{"anchor_id": anchorID})
	if h.last().SessionID != real.SessionID {
		t.Error("with no stored profile the guard must not refuse")
	}
}

// 🔴 THE RACE THIS CACHE EXISTS FOR, ON BOTH WRITE PATHS.
//
// Production writes events through a buffer that flushes every second, so the id the
// server hands the browser names a row that DOES NOT EXIST YET. Here the store is told
// to know nothing — permanently — which is that window made absolute. Before the
// cache, the anchored follow-up found no parent and minted a fresh identity from the
// current address; a customer navigating /sites/:id → /journeys → back inside one
// second became two rows in their own Visitors list.
//
// 🔴 BOTH SUBTESTS MATTER, AND THE BUFFERED ONE IS THE ONE PRODUCTION RUNS. A first
// draft of this test covered only the synchronous path, and a mutation proving it —
// deleting the cache write from the buffered branch — SURVIVED. The path that ships
// had no coverage at all.
//
// 🔴 THE ADDRESS CHANGES AND THE DATABASE IS BLIND. Both halves are load-bearing:
// with the same address the assertion passes without any cache, and with a database
// that can see the parent it passes without the cache too.
//
// MUTATION CHECK: delete either anchorCache.Put call site, or make the handler read
// the database first, and the matching subtest goes red.
func TestAnchorInheritsWhileTheAsynchronousWriteIsStillInFlight(t *testing.T) {
	withLegacyIdentity(t)
	for _, tc := range []struct {
		name     string
		buffered bool
	}{
		{"buffered write path (production)", true},
		{"synchronous write path", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := miniredis.RunT(t)
			rdb := redis.NewClient(&redis.Options{Addr: m.Addr()})
			t.Cleanup(func() { _ = rdb.Close() })

			var buf *eventbuffer.EventBuffer
			if tc.buffered {
				// * Never Start()ed: Enqueue succeeds and nothing ever drains to the
				// * database, which is precisely the unflushed window.
				buf = eventbuffer.New(nil, nil)
			}
			h := newAnchorHarnessFull(t, anchorSite(), identityanchor.New(rdb), buf)
			// * The database has not caught up — and never will, for this test.
			h.lookup = func(string) (*database.IdentityAnchor, error) { return nil, nil }

			anchorID := h.send(addressA, chromeMac, map[string]any{})
			h.send(addressB, chromeMac, map[string]any{"anchor_id": anchorID})

			var parent, child *database.Event
			if tc.buffered {
				got := h.drainBuffered()
				if len(got) != 2 {
					t.Fatalf("enqueued %d events, want 2", len(got))
				}
				parent, child = got[0], got[1]
			} else {
				if len(h.stored) != 2 {
					t.Fatalf("stored %d events, want 2", len(h.stored))
				}
				parent, child = h.stored[0], h.stored[1]
			}

			if child.SessionID != parent.SessionID {
				t.Errorf("session forked while the write was in flight: %s vs %s", child.SessionID, parent.SessionID)
			}
			if child.VisitorID == nil || parent.VisitorID == nil || *child.VisitorID != *parent.VisitorID {
				t.Errorf("visitor forked while the write was in flight: %v vs %v", child.VisitorID, parent.VisitorID)
			}
		})
	}
}

// The control. Same sequence, same blind database, NO cache — it must fork, or the
// test above is not measuring the cache.
func TestWithoutTheCacheTheInFlightAnchorStillForks(t *testing.T) {
	h := newAnchorHarness(t, anchorSite())
	h.lookup = func(string) (*database.IdentityAnchor, error) { return nil, nil }

	anchorID := h.send(addressA, chromeMac, map[string]any{})
	parent := h.last()
	h.send(addressB, chromeMac, map[string]any{"anchor_id": anchorID})

	if h.last().SessionID == parent.SessionID {
		t.Fatal("control failed: with no cache and a blind database the identity MUST fork, " +
			"otherwise the race test above proves nothing")
	}
}

// A quarantined or dropped event is never cached, so a tab anchored to one falls
// through to the database — which does not hold it either — and re-derives. Pinned
// because the handler hands out an id on those paths, and caching them would let a
// tab inherit from an event nobody stored.
func TestADroppedParentIsNotInheritableFromTheCache(t *testing.T) {
	m := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: m.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	cache := identityanchor.New(rdb)

	h := newAnchorHarnessWithCache(t, anchorSite(), cache)
	h.lookup = func(string) (*database.IdentityAnchor, error) { return nil, nil }

	anchorID := h.send(addressA, chromeMac, map[string]any{})
	parent := h.last()
	// * Simulate the drop: the id was returned to the browser, but nothing was kept.
	m.FlushAll()

	h.send(addressB, chromeMac, map[string]any{"anchor_id": anchorID})
	if h.last().SessionID == parent.SessionID {
		t.Error("inherited from an event that was never stored")
	}
}
