package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/eventbuffer"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/sendonce"
)

// * A site's first visit is stamped where it is admitted (an internal note,
// * the second read's F1).
// *
// * A site's address can be changed until its first visit, and a visit is hashed with the address it was admitted
// * under. The event buffer stamps a site only after its flush, so between "ingest read the site" and that stamp a
// * change of address could commit, and the site ended up at its new address holding a visit of the old one. Ingest
// * therefore stamps the first visit itself, before it accepts the event, in a statement that carries the address
// * the request read (database.Client.StampFirstVisitAt); the database decides which of the two came first. These
// * tests hold ingest's half: when the stamp is asked, with what, and what becomes of an event whose stamp was not
// * made. The statement's own half is proven against Postgres (TestTheFirstVisitStampAndTheChangeOfAddress).
// *
// * MUTATION CHECK: drop the stamp and the first test stores a visit without one; stamp whatever the site's row
// * said and a visited site is stamped; name the claim in place of the registered address and the www twin's case
// * goes red; accept the event whatever the stamp answered and "not stamped" stores a row; leave out forgetSend
// * there and the retry is answered as a repeat and never stored; stamp where the page rules turn an event away,
// * or stamp test traffic, and the third test counts a stamp. On the path with the event buffer (the last test,
// * the one production takes): make the stamp only on the direct path and a first visit is queued unstamped; do
// * not ask the buffer for room first and a first visit that is turned away for want of room stamps its site; keep
// * the key of an event that found no room and its retry reads as a repeat; leave the counter out and an event
// * that was stamped and then found no room goes uncounted.

type firstVisitHarness struct {
	t      *testing.T
	site   *database.Site
	router *gin.Engine
	// order is what happened, in order: "stamp <site> <address>" and "store <site>".
	order []string
	// stamp answers the next stamps; nil makes every stamp.
	stamp func() (bool, error)
}

func newFirstVisitHarness(t *testing.T, site *database.Site) *firstVisitHarness {
	t.Helper()
	return newFirstVisitHarnessOn(t, site, nil)
}

// newFirstVisitHarnessOn is the harness with the event buffer in front of the store, as production has it, when
// buf is set: an accepted event is then queued in buf and never reaches the stand-in's createEvent.
func newFirstVisitHarnessOn(t *testing.T, site *database.Site, buf *eventbuffer.EventBuffer) *firstVisitHarness {
	t.Helper()
	gin.SetMode(gin.TestMode)
	h := &firstVisitHarness{t: t, site: site}
	db := &mockEventStore{
		getSiteByDomain: func(context.Context, string) (*database.Site, error) {
			cp := *h.site
			return &cp, nil
		},
		stampFirstVisit: func(_ context.Context, siteID, host string, seenAt time.Time) (bool, error) {
			if seenAt.IsZero() || seenAt.Location() != time.UTC {
				t.Errorf("the stamp's time is %v; want the moment of the request, in UTC", seenAt)
			}
			h.order = append(h.order, "stamp "+siteID+" "+host)
			if h.stamp != nil {
				return h.stamp()
			}
			return true, nil
		},
		createEvent: func(_ context.Context, event *database.Event) error {
			h.order = append(h.order, "store "+event.SiteID)
			return nil
		},
	}
	m := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: m.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	h.router = gin.New()
	h.router.POST("/events", CreateEventHandler(db, buf, nil, nil, nil, nil, nil, nil, WithSendOnce(sendonce.NewWithBound(rdb, 5*time.Second))))
	return h
}

// post sends one pageview of https://<pageHost><path> whose tag names claim, with an idempotency key when key is set.
func (h *firstVisitHarness) post(pageHost, path, claim, key string) *httptest.ResponseRecorder {
	h.t.Helper()
	body := map[string]any{"url": "https://" + pageHost + path, "domain": claim, "screen": map[string]int{"width": 1440, "height": 900}}
	if key != "" {
		body["idempotency_key"] = key
	}
	raw, err := json.Marshal(body)
	if err != nil {
		h.t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://"+pageHost)
	req.Header.Set("User-Agent", "Mozilla/5.0")
	w := httptest.NewRecorder()
	h.router.ServeHTTP(w, req)
	return w
}

func (h *firstVisitHarness) happened() string { return strings.Join(h.order, " | ") }

func unvisitedSite() *database.Site {
	return &database.Site{ID: "site-1", Domain: "example.com", UserID: "u1", CollectPagePaths: true, CollectGeoData: "none"}
}

// The stamp is made before the event is accepted, for the site's registered address, and only for a site whose row
// showed no first visit.
func TestASitesFirstVisitIsStampedBeforeItIsAccepted(t *testing.T) {
	h := newFirstVisitHarness(t, unvisitedSite())
	if w := h.post("example.com", "/pricing", "example.com", ""); w.Code != http.StatusAccepted {
		t.Fatalf("a first visit answered %d (%s), want 202", w.Code, strings.TrimSpace(w.Body.String()))
	}
	if got := h.happened(); got != "stamp site-1 example.com | store site-1" {
		t.Errorf("a first visit: %q; want the stamp of the site at its address, then the event", got)
	}

	// * A tag that names the site's www twin: the stamp carries the address the site is REGISTERED under, which is
	// * what a change of address would replace, never the claim.
	h.order = nil
	if w := h.post("www.example.com", "/pricing", "www.example.com", ""); w.Code != http.StatusAccepted {
		t.Fatalf("a first visit by the www twin answered %d, want 202", w.Code)
	}
	if got := h.happened(); got != "stamp site-1 example.com | store site-1" {
		t.Errorf("a first visit by the www twin: %q; want the stamp to name the registered address", got)
	}

	// * A site whose row shows its first visit is locked already: nothing is stamped, on any event.
	visited := unvisitedSite()
	visited.FirstEventAt = visitedAt
	h = newFirstVisitHarness(t, visited)
	if w := h.post("example.com", "/pricing", "example.com", ""); w.Code != http.StatusAccepted {
		t.Fatalf("a visit of a visited site answered %d, want 202", w.Code)
	}
	if got := h.happened(); got != "store site-1" {
		t.Errorf("a visit of a site with its first visit: %q; want the event alone", got)
	}
}

// A stamp that was not made (the site's address changed between the read and the stamp, or the database did not
// answer) is no refusal: nothing is stored, the answer is one the tracker sends again, and the send's key is given
// back so that the retry is stored once the site can be decided.
func TestAnEventWhoseFirstVisitWasNotStampedIsGivenBack(t *testing.T) {
	for _, tc := range []struct {
		label string
		stamp func() (bool, error)
	}{
		{"the site has another address by now", func() (bool, error) { return false, nil }},
		{"the database did not answer", func() (bool, error) { return false, errors.New("pq: the connection is away") }},
	} {
		h := newFirstVisitHarness(t, unvisitedSite())
		h.stamp = tc.stamp
		w := h.post("example.com", "/pricing", "example.com", sendOnceKeyA)
		if w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), "connection") {
			t.Errorf("%s: answered %d (%s); want 500 without the cause", tc.label, w.Code, strings.TrimSpace(w.Body.String()))
		}
		if got := h.happened(); got != "stamp site-1 example.com" {
			t.Errorf("%s: %q; want the stamp asked and nothing stored", tc.label, got)
		}

		// * The tracker sends it again with the same key. The stamp is made this time.
		h.order, h.stamp = nil, nil
		if w := h.post("example.com", "/pricing", "example.com", sendOnceKeyA); w.Code != http.StatusAccepted {
			t.Errorf("%s: the retry answered %d, want 202", tc.label, w.Code)
		}
		if got := h.happened(); got != "stamp site-1 example.com | store site-1" {
			t.Errorf("%s: the retry: %q; want it stamped and stored (its key was not given back?)", tc.label, got)
		}
	}
}

// An event that is turned away stamps nothing: a request that is not stored must not lock a site's address.
func TestAnEventThatIsTurnedAwayStampsNothing(t *testing.T) {
	// * Excluded by the site's own page rule: answered 202, stored nowhere.
	excluded := unvisitedSite()
	excluded.PageRules = json.RawMessage(`[{"type":"exclude","pattern":"/admin/**"}]`)
	h := newFirstVisitHarness(t, excluded)
	if w := h.post("example.com", "/admin/users", "example.com", ""); w.Code != http.StatusAccepted {
		t.Fatalf("an excluded page answered %d, want 202", w.Code)
	}
	if got := h.happened(); got != "" {
		t.Errorf("a page the site excludes: %q; want nothing stamped and nothing stored", got)
	}
	// The control: the same site's other pages are stamped and stored, so the rule above is what held it back.
	if h.post("example.com", "/pricing", "example.com", ""); h.happened() != "stamp site-1 example.com | store site-1" {
		t.Fatalf("the control (a page the site does not exclude): %q", h.happened())
	}

	// * A page that is not the site's: refused before anything is spent.
	h = newFirstVisitHarness(t, unvisitedSite())
	if w := h.post("elsewhere.org", "/", "example.com", ""); w.Code != http.StatusForbidden {
		t.Fatalf("a page outside the site answered %d, want 403", w.Code)
	}
	if got := h.happened(); got != "" {
		t.Errorf("a page outside the site: %q; want nothing", got)
	}

	// * Test traffic is answered like a stored event and never stored, so it never stamps either.
	SetTestTrafficDomains([]string{"example.com"})
	t.Cleanup(func() { SetTestTrafficDomains(nil) })
	h = newFirstVisitHarness(t, unvisitedSite())
	if w := h.post("example.com", "/pricing", "example.com", ""); w.Code != http.StatusAccepted {
		t.Fatalf("test traffic answered %d, want 202", w.Code)
	}
	if got := h.happened(); got != "" {
		t.Errorf("test traffic: %q; want nothing stamped and nothing stored", got)
	}
}

// The same on the path production takes, with the event buffer in front of the store. The stamp is asked before the
// event is queued and an event whose stamp was not made is not queued. And the one exit that stores nothing and
// cannot stand above the stamp, a buffer without room, is asked BEFORE it: through a time without room a first
// visit is turned away unstamped, like any other event. What is left is a moment's race (room before the stamp,
// none after it), and that is counted.
func TestWithTheEventBufferTheStampComesFirstAndNotWithoutRoom(t *testing.T) {
	buf := eventbuffer.New(nil, nil) // never started: Enqueue is the persist point, and nothing drains it
	queued := func() int { n, _, _ := buf.Stats(); return n }
	fill := func() {
		for buf.Enqueue(&database.Event{}) {
		}
	}
	h := newFirstVisitHarnessOn(t, unvisitedSite(), buf)

	// * The stamp, then the queue.
	h.stamp = func() (bool, error) {
		h.order = append(h.order, fmt.Sprintf("%d queued when the stamp was asked", queued()))
		return true, nil
	}
	if w := h.post("example.com", "/pricing", "example.com", ""); w.Code != http.StatusAccepted {
		t.Fatalf("a first visit answered %d (%s), want 202", w.Code, strings.TrimSpace(w.Body.String()))
	}
	if got := h.happened(); got != "stamp site-1 example.com | 0 queued when the stamp was asked" || queued() != 1 {
		t.Errorf("a first visit: %q with %d queued; want the stamp asked with nothing queued yet, and then one event queued", got, queued())
	}

	// * Not stamped: not queued.
	h.order, h.stamp = nil, func() (bool, error) { return false, nil }
	if w := h.post("example.com", "/pricing", "example.com", ""); w.Code != http.StatusInternalServerError {
		t.Errorf("an event whose stamp was not made answered %d, want 500", w.Code)
	}
	if queued() != 1 {
		t.Errorf("an event whose stamp was not made was queued (%d in the buffer, want the 1 from before)", queued())
	}

	// * No room: turned away before the stamp, counted as a refused event, and its key given back.
	fill()
	_, capacity, refusedBefore := buf.Stats()
	if queued() != capacity {
		t.Fatalf("the buffer holds %d of %d: it is not full, and what follows proves nothing", queued(), capacity)
	}
	h.order, h.stamp = nil, nil
	w := h.post("example.com", "/pricing", "example.com", sendOnceKeyA)
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "5" {
		t.Errorf("a first visit without room answered %d (Retry-After %q); want 503 and 5", w.Code, w.Header().Get("Retry-After"))
	}
	if got := h.happened(); got != "" {
		t.Errorf("a first visit without room: %q; want no stamp (a request that is turned away must not lock a site's address)", got)
	}
	if _, _, refused := buf.Stats(); refused != refusedBefore+1 {
		t.Errorf("the buffer counts %d refused events, want %d: one turned away before the stamp is refused like any other", refused, refusedBefore+1)
	}
	// Room again: the tracker's retry, with the same key, is stamped and queued.
	if _, ok := buf.TryDequeueForTest(); !ok {
		t.Fatal("could not make room")
	}
	if w := h.post("example.com", "/pricing", "example.com", sendOnceKeyA); w.Code != http.StatusAccepted {
		t.Errorf("the retry once there was room answered %d, want 202", w.Code)
	}
	if got := h.happened(); got != "stamp site-1 example.com" || queued() != capacity {
		t.Errorf("the retry once there was room: %q with %d of %d queued; want it stamped and queued (its key was not given back?)", got, queued(), capacity)
	}

	// * Room before the stamp and none after it: the site is stamped, the event is answered 503, and that is counted.
	if _, ok := buf.TryDequeueForTest(); !ok {
		t.Fatal("could not make room")
	}
	countedBefore := testutil.ToFloat64(metrics.IngestFirstVisitStampedNotStored)
	h.order, h.stamp = nil, func() (bool, error) { fill(); return true, nil }
	if w := h.post("example.com", "/pricing", "example.com", sendOnceKeyB); w.Code != http.StatusServiceUnavailable {
		t.Errorf("an event whose room went while its site was stamped answered %d, want 503", w.Code)
	}
	if got := h.happened(); got != "stamp site-1 example.com" {
		t.Errorf("an event whose room went while its site was stamped: %q; want the stamp asked", got)
	}
	if got := testutil.ToFloat64(metrics.IngestFirstVisitStampedNotStored); got != countedBefore+1 {
		t.Errorf("stamped and not stored was counted %v times, want once", got-countedBefore)
	}
	// Its retry reads the site as visited: no second stamp, and it is queued like any other event.
	stamped := unvisitedSite()
	stamped.FirstEventAt = visitedAt
	h.site, h.order, h.stamp = stamped, nil, nil
	if _, ok := buf.TryDequeueForTest(); !ok {
		t.Fatal("could not make room")
	}
	if w := h.post("example.com", "/pricing", "example.com", sendOnceKeyB); w.Code != http.StatusAccepted {
		t.Errorf("the retry of a stamped event answered %d, want 202", w.Code)
	}
	if got := h.happened(); got != "" || queued() != capacity {
		t.Errorf("the retry of a stamped event: %q with %d of %d queued; want no second stamp and the event queued", got, queued(), capacity)
	}
}
