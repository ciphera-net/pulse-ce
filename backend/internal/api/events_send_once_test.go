package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/sendonce"
)

// * Tracker 1.10.0 sends an event again when its send failed before an answer or was answered 408, 429
// * or 5xx, carrying the same idempotency_key (an internal note).
// * These pin the server's half: a retry of an event that was answered is answered again and NOT stored,
// * and a send the handler kept nothing of gives its key back, so its retry IS stored.
// *
// * As in events_retired_event_test.go, the assertions are on rows written, never on the status alone:
// * the endpoint answers 202 on every accepting path by design.

const (
	sendOnceKeyA = "3f2504e0-4f89-41d3-9a0c-0305e82c3301"
	sendOnceKeyB = "9a7b330a-a736-41e5-9e7a-1f9a5f0e0c11"
)

type sendOnceHarness struct {
	router  *gin.Engine
	rows    []*database.Event
	failing int // the next n writes fail
}

func newSendOnceHarness(t *testing.T, withGuard bool) *sendOnceHarness {
	t.Helper()
	gin.SetMode(gin.TestMode)
	h := &sendOnceHarness{}
	site := &database.Site{
		ID: "site-1", Domain: "example.com", UserID: "u1",
		CollectPagePaths: true, CollectGeoData: "none",
	}
	db := &mockEventStore{
		getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) { return site, nil },
		createEvent: func(ctx context.Context, event *database.Event) error {
			if h.failing > 0 {
				h.failing--
				return errors.New("write refused")
			}
			h.rows = append(h.rows, event)
			return nil
		},
	}
	var opts []EventHandlerOption
	if withGuard {
		m := miniredis.RunT(t)
		rdb := redis.NewClient(&redis.Options{Addr: m.Addr()})
		t.Cleanup(func() { _ = rdb.Close() })
		opts = append(opts, WithSendOnce(sendonce.NewWithBound(rdb, 5*time.Second)))
	}
	h.router = gin.New()
	h.router.POST("/events", CreateEventHandler(db, nil, nil, nil, nil, nil, nil, nil, opts...))
	return h
}

func (h *sendOnceHarness) post(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/events", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://example.com")
	req.Header.Set("User-Agent", "Mozilla/5.0")
	w := httptest.NewRecorder()
	h.router.ServeHTTP(w, req)
	return w
}

func pageviewWithKey(key string) string {
	k := ""
	if key != "" {
		k = `,"idempotency_key":"` + key + `"`
	}
	return `{"domain":"example.com","url":"https://example.com/pricing","title":"Pricing","screen":{"width":1440,"height":900}` + k + `}`
}

func TestARetriedSendIsStoredOnceAndAnsweredTheSame(t *testing.T) {
	h := newSendOnceHarness(t, true)
	first := h.post(t, pageviewWithKey(sendOnceKeyA))
	retry := h.post(t, pageviewWithKey(sendOnceKeyA))
	if len(h.rows) != 1 {
		t.Fatalf("a retried send was stored %d times, want once", len(h.rows))
	}
	if h.rows[0].ID != sendOnceKeyA {
		t.Errorf("stored id %q, want the idempotency key %q", h.rows[0].ID, sendOnceKeyA)
	}
	if first.Code != http.StatusAccepted || retry.Code != first.Code || retry.Body.String() != first.Body.String() {
		t.Fatalf("the repeat was answered differently:\n first %d %s\n retry %d %s",
			first.Code, first.Body.String(), retry.Code, retry.Body.String())
	}
}

func TestEventsWithTheirOwnKeysAreEachStored(t *testing.T) {
	h := newSendOnceHarness(t, true)
	h.post(t, pageviewWithKey(sendOnceKeyA))
	h.post(t, pageviewWithKey(sendOnceKeyB))
	if len(h.rows) != 2 {
		t.Fatalf("two events with different keys stored %d rows, want 2", len(h.rows))
	}
}

// * A send without a key (an older tracker, an integration) is stored every time, as before.
func TestSendsWithoutAKeyAreStoredEveryTime(t *testing.T) {
	h := newSendOnceHarness(t, true)
	h.post(t, pageviewWithKey(""))
	h.post(t, pageviewWithKey(""))
	if len(h.rows) != 2 {
		t.Fatalf("two keyless sends stored %d rows, want 2", len(h.rows))
	}
}

// * The write failed, the client was told 500 and retries: the key was given back, so the retry is
// * stored. Without forgetSend on that exit the retry would be answered as a repeat and the event lost.
func TestAFailedWriteGivesTheKeyBackSoTheRetryIsStored(t *testing.T) {
	h := newSendOnceHarness(t, true)
	h.failing = 1
	if w := h.post(t, pageviewWithKey(sendOnceKeyA)); w.Code != http.StatusInternalServerError {
		t.Fatalf("first send answered %d, want 500 from the failed write", w.Code)
	}
	if len(h.rows) != 0 {
		t.Fatalf("the failed write left %d rows", len(h.rows))
	}
	h.post(t, pageviewWithKey(sendOnceKeyA))
	if len(h.rows) != 1 {
		t.Fatalf("the retry after a failed write stored %d rows, want 1", len(h.rows))
	}
	h.post(t, pageviewWithKey(sendOnceKeyA))
	if len(h.rows) != 1 {
		t.Fatalf("a third send after the stored retry stored again (%d rows)", len(h.rows))
	}
}

// * The control: without the guard the same key is stored twice (two rows with one id and two
// * timestamps, which pulse.events never merges). The guard is what makes the difference.
func TestWithoutTheGuardARetryIsStoredTwice(t *testing.T) {
	h := newSendOnceHarness(t, false)
	h.post(t, pageviewWithKey(sendOnceKeyA))
	h.post(t, pageviewWithKey(sendOnceKeyA))
	if len(h.rows) != 2 {
		t.Fatalf("without the guard, %d rows; the control expects the duplicate (2)", len(h.rows))
	}
}

// * A custom event is claimed like a pageview.
func TestARetriedCustomEventIsStoredOnce(t *testing.T) {
	h := newSendOnceHarness(t, true)
	body := `{"domain":"example.com","url":"https://example.com/pricing","name":"signup","screen":{"width":1440,"height":900},"idempotency_key":"` + sendOnceKeyA + `"}`
	h.post(t, body)
	h.post(t, body)
	if len(h.rows) != 1 {
		t.Fatalf("a retried custom event was stored %d times, want once", len(h.rows))
	}
}
