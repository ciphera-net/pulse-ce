//go:build !community

package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/realtime"
	"github.com/ciphera/pulse-backend/internal/spool"
)

// * The edge spool's replay (PUL-87) hands what the bunny.net standby kept to the SAME ingest handler through
// * ReplayIngest. These pin what the replay marker changes (no address, a per-event identity, the edge's time, no live
// * presence) and, with controls, that live ingest is unchanged. Assertions are on the rows written, as in
// * events_send_once_test.go: the endpoint answers 202 on every accepting path by design.

const replayUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 14_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Safari/605.1.15"

type replayHarness struct {
	rows   []*database.Event
	ingest spool.Ingest
	live   *gin.Engine
}

func newReplayHarness(t *testing.T, tracker *realtime.Tracker) *replayHarness {
	t.Helper()
	gin.SetMode(gin.TestMode)
	h := &replayHarness{}
	site := &database.Site{
		ID: "site-1", Domain: "example.com", UserID: "u1",
		CollectPagePaths: true, CollectGeoData: "none",
	}
	db := &mockEventStore{
		getSiteByDomain: func(ctx context.Context, domain string) (*database.Site, error) { return site, nil },
		createEvent: func(ctx context.Context, event *database.Event) error {
			h.rows = append(h.rows, event)
			return nil
		},
	}
	events := CreateEventHandler(db, nil, nil, nil, tracker, nil, nil, nil)
	h.ingest = ReplayIngest(events, UpdateMetricsHandler(nil))
	h.live = gin.New()
	h.live.Use(StoreClientIPMiddleware())
	h.live.POST(spool.PathEvents, events)
	return h
}

func replayRecord(key string, receivedAt time.Time) spool.Record {
	return spool.Record{
		V: 1, Kind: spool.KindEvent, ReceivedAt: receivedAt, Path: spool.PathEvents,
		Headers: map[string]string{
			"origin": "https://example.com", "user-agent": replayUA, "content-type": "application/json",
			"accept-language": "nl-BE", "cdn-requestcountrycode": "BE",
		},
		Body: pageviewWithKey(key),
	}
}

func (h *replayHarness) postLive(t *testing.T, key, address string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, spool.PathEvents, strings.NewReader(pageviewWithKey(key)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://example.com")
	req.Header.Set("User-Agent", replayUA)
	req.Header.Set("X-Forwarded-For", address)
	w := httptest.NewRecorder()
	h.live.ServeHTTP(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("live post answered %d %s", w.Code, w.Body.String())
	}
}

func TestAReplayedEventIsStoredAtTheEdgesTimeUnderItsKey(t *testing.T) {
	h := newReplayHarness(t, nil)
	received := time.Now().Add(-37 * time.Minute).UTC().Truncate(time.Millisecond)
	if status := h.ingest(context.Background(), replayRecord(sendOnceKeyA, received)); status != http.StatusAccepted {
		t.Fatalf("replay answered %d, want 202", status)
	}
	if len(h.rows) != 1 {
		t.Fatalf("stored %d rows, want 1", len(h.rows))
	}
	e := h.rows[0]
	if e.ID != sendOnceKeyA {
		t.Errorf("id %q, want the key %q", e.ID, sendOnceKeyA)
	}
	if !e.Timestamp.Equal(received) {
		t.Errorf("timestamp %s, want the edge's receive time %s", e.Timestamp, received)
	}
	if d := time.Since(e.CreatedAt); d < 0 || d > 5*time.Second {
		t.Errorf("created_at %s is not the moment it was stored", e.CreatedAt)
	}
}

func TestReplayedEventsOfOneBrowserAreSeparateVisitors(t *testing.T) {
	h := newReplayHarness(t, nil)
	at := time.Now().Add(-5 * time.Minute)
	h.ingest(context.Background(), replayRecord(sendOnceKeyA, at))
	h.ingest(context.Background(), replayRecord(sendOnceKeyB, at.Add(time.Second)))
	// * Control: two LIVE events from one address and browser are one visitor, so the comparison can tell.
	h.postLive(t, "0d9f3c1e-7a4b-4c2d-8e5f-6a7b8c9d0e1f", "203.0.113.9")
	h.postLive(t, "1e0a4d2f-8b5c-4d3e-9f6a-7b8c9d0e1f2a", "203.0.113.9")
	if len(h.rows) != 4 {
		t.Fatalf("stored %d rows, want 4", len(h.rows))
	}
	if h.rows[0].SessionID == "" || h.rows[0].SessionID == h.rows[1].SessionID {
		t.Errorf("two replayed events of one browser share session %q: with no address they must not collapse into one",
			h.rows[0].SessionID)
	}
	if h.rows[2].SessionID != h.rows[3].SessionID {
		t.Errorf("control: two live events from one address and browser got different sessions")
	}
	if h.rows[0].SessionID == h.rows[2].SessionID {
		t.Errorf("a replayed event shares a live visitor's session")
	}
}

func TestAReplayedEventIsNeverDatedMoreThanADayBackNorAhead(t *testing.T) {
	h := newReplayHarness(t, nil)
	h.ingest(context.Background(), replayRecord(sendOnceKeyA, time.Now().Add(-50*time.Hour)))
	h.ingest(context.Background(), replayRecord(sendOnceKeyB, time.Now().Add(time.Hour)))
	if len(h.rows) != 2 {
		t.Fatalf("stored %d rows, want 2", len(h.rows))
	}
	if d := time.Since(h.rows[0].Timestamp) - spool.MaxAge; d < -5*time.Second || d > 5*time.Second {
		t.Errorf("a record 50 h old was dated %s ago, want %s", time.Since(h.rows[0].Timestamp), spool.MaxAge)
	}
	if d := time.Since(h.rows[1].Timestamp); d < 0 || d > 5*time.Second {
		t.Errorf("a record from the future was dated %s, want now", h.rows[1].Timestamp)
	}
}

func TestAReplayHasNoAddress(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, spool.PathEvents, nil)
	c.Set("clientIP", "203.0.113.9")
	if got := getClientIP(c); got != "203.0.113.9" {
		t.Fatalf("control: live getClientIP = %q", got)
	}
	c.Request = c.Request.WithContext(spool.WithReplay(c.Request.Context(), spool.Replay{ReceivedAt: time.Now()}))
	if got := getClientIP(c); got != "" {
		t.Errorf("a replayed request has address %q, want none", got)
	}
	if got := identityAddress(c, "3F2504E0-4F89-41D3-9A0C-0305E82C3301"); got != "spool:3f2504e0-4f89-41d3-9a0c-0305e82c3301" {
		t.Errorf("identity stand-in = %q", got)
	}
}

func TestAReplayedPageviewIsNotALiveVisitor(t *testing.T) {
	m := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: m.Addr()})
	tracker := realtime.NewTracker(rdb)
	t.Cleanup(func() { _ = tracker.Close(); _ = rdb.Close() })
	h := newReplayHarness(t, tracker)
	h.ingest(context.Background(), replayRecord(sendOnceKeyA, time.Now().Add(-20*time.Minute)))
	if n, err := tracker.GetActiveVisitorsCount("site-1"); err != nil || n != 0 {
		t.Fatalf("a pageview from 20 minutes ago counts as %d live visitors (err %v), want 0", n, err)
	}
	// * Control: a pageview of seconds ago is a live visitor, replayed or not, so the rule is the event's age.
	h.ingest(context.Background(), replayRecord(sendOnceKeyB, time.Now().Add(-10*time.Second)))
	if n, err := tracker.GetActiveVisitorsCount("site-1"); err != nil || n != 1 {
		t.Fatalf("control: a pageview of 10 s ago counts as %d live visitors (err %v), want 1", n, err)
	}
	if len(h.rows) != 2 {
		t.Fatalf("stored %d rows, want 2", len(h.rows))
	}
}
