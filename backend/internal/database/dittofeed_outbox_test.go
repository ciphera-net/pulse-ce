//go:build !community

package database_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/iris"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// The Dittofeed path's tables against the migrated schema (migration 254): the outbox's lease, backoff and dead
// letters, the routed messages' exactly-once claim, and the chokepoint's routed and fallback branches.

func TestDittofeedOutbox(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.DB().Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	// * The table is shared by every test in this package's run: start from it empty, and leave it so.
	exec(`DELETE FROM dittofeed_outbox`)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM dittofeed_outbox`) })
	at := time.Date(2026, 11, 6, 13, 0, 0, 0, time.UTC)
	track := database.DittofeedTrack{MessageID: "m-1", UserID: uuid.NewString(), Event: "site_import_completed",
		Properties: map[string]any{"n": 1}, OccurredAt: at}

	t.Run("an event is written once", func(t *testing.T) {
		if fresh, err := db.EnqueueDittofeedTrack(ctx, track); err != nil || !fresh {
			t.Fatalf("first enqueue: %v %v", fresh, err)
		}
		if fresh, err := db.EnqueueDittofeedTrack(ctx, track); err != nil || fresh {
			t.Errorf("the same message id again: %v %v, want a no-op", fresh, err)
		}
		if _, err := db.EnqueueDittofeedTrack(ctx, database.DittofeedTrack{MessageID: "m-x", UserID: "u", Event: "e"}); err == nil {
			t.Error("an event with no instant was written")
		}
	})

	t.Run("a claim leases the row, a failure defers it, a refusal parks it", func(t *testing.T) {
		rows, err := db.ClaimDittofeedOutbox(ctx, 10)
		if err != nil || len(rows) != 1 {
			t.Fatalf("claim: %+v %v", rows, err)
		}
		r := rows[0]
		if r.MessageID != "m-1" || r.UserID != track.UserID || r.Event != track.Event || !r.OccurredAt.Equal(at) ||
			r.Properties["n"] != float64(1) || r.Attempts != 0 {
			t.Errorf("claimed %+v: the row as written", r)
		}
		if again, err := db.ClaimDittofeedOutbox(ctx, 10); err != nil || len(again) != 0 {
			t.Errorf("a leased row was claimed again: %+v %v", again, err)
		}
		if err := db.DeferDittofeedOutboxRows(ctx, []int64{r.ID}, "dittofeed: POST answered 502"); err != nil {
			t.Fatal(err)
		}
		var attempts int
		var wait float64
		if err := db.DB().QueryRow(`SELECT attempts, EXTRACT(EPOCH FROM next_attempt_at - NOW()) FROM dittofeed_outbox WHERE id = $1`, r.ID).
			Scan(&attempts, &wait); err != nil {
			t.Fatal(err)
		}
		if attempts != 1 || wait <= 0 || wait > 2 {
			t.Errorf("after one failure: attempts %d, next attempt in %.1f s, want 1 and up to 2 s", attempts, wait)
		}
		exec(`UPDATE dittofeed_outbox SET next_attempt_at = NOW() - interval '1 second' WHERE id = $1`, r.ID)
		if rows, err := db.ClaimDittofeedOutbox(ctx, 10); err != nil || len(rows) != 1 || rows[0].Attempts != 1 {
			t.Fatalf("a due deferred row: %+v %v", rows, err)
		}
		if err := db.DeadLetterDittofeedOutboxRows(ctx, []int64{r.ID}, "dittofeed: POST answered 400"); err != nil {
			t.Fatal(err)
		}
		exec(`UPDATE dittofeed_outbox SET next_attempt_at = NOW() - interval '1 second' WHERE id = $1`, r.ID)
		if rows, err := db.ClaimDittofeedOutbox(ctx, 10); err != nil || len(rows) != 0 {
			t.Errorf("a dead letter was claimed: %+v %v", rows, err)
		}
		depth, _, dead, err := db.DittofeedOutboxStats(ctx)
		if err != nil || depth != 0 || dead != 1 {
			t.Errorf("stats: depth %d dead %d %v, want 0 and 1", depth, dead, err)
		}
	})

	t.Run("delivered rows are deleted; the age gauge reads the oldest waiting row", func(t *testing.T) {
		track2 := track
		track2.MessageID = "m-2"
		if _, err := db.EnqueueDittofeedTrack(ctx, track2); err != nil {
			t.Fatal(err)
		}
		exec(`UPDATE dittofeed_outbox SET created_at = NOW() - interval '90 seconds' WHERE message_id = 'm-2'`)
		depth, age, _, err := db.DittofeedOutboxStats(ctx)
		if err != nil || depth != 1 || age < 89 || age > 120 {
			t.Errorf("stats: depth %d age %.0f %v, want 1 and about 90 s", depth, age, err)
		}
		rows, err := db.ClaimDittofeedOutbox(ctx, 10)
		if err != nil || len(rows) != 1 {
			t.Fatalf("claim: %+v %v", rows, err)
		}
		if err := db.DeleteDittofeedOutboxRows(ctx, []int64{rows[0].ID}); err != nil {
			t.Fatal(err)
		}
		if depth, age, _, err := db.DittofeedOutboxStats(ctx); err != nil || depth != 0 || age != 0 {
			t.Errorf("after delete: depth %d age %.0f %v, want 0 and 0", depth, age, err)
		}
	})
}

func TestDittofeedMessages(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := uuid.NewString()
	id := "site_import_completed:" + uuid.NewString()
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM dittofeed_messages WHERE org_id = $1`, org)
		_, _ = db.DB().Exec(`DELETE FROM dittofeed_outbox WHERE user_id = $1`, org)
	})
	req := json.RawMessage(`{"type_key":"site_import_completed","dedup_key":"` + id + `"}`)

	if fresh, err := db.StoreDittofeedMessage(ctx, id, "site_import_completed", org, req, time.Now()); err != nil || !fresh {
		t.Fatalf("store: %v %v", fresh, err)
	}
	if fresh, err := db.StoreDittofeedMessage(ctx, id, "site_import_completed", org, req, time.Now()); err != nil || fresh {
		t.Errorf("the same message again: %v %v, want a no-op", fresh, err)
	}
	var outbox int
	var event, user string
	if err := db.DB().QueryRow(`SELECT count(*), min(event), min(user_id) FROM dittofeed_outbox WHERE message_id = $1`, id).
		Scan(&outbox, &event, &user); err != nil || outbox != 1 || event != "site_import_completed" || user != org {
		t.Errorf("outbox: %d rows, event %q, user %q, %v: want one row, the type, the workspace", outbox, event, user, err)
	}
	// * Sent and deleted, then a late copy (the other replica's producer): no second outbox row, so no second run.
	if _, err := db.DB().Exec(`DELETE FROM dittofeed_outbox WHERE message_id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if fresh, err := db.StoreDittofeedMessage(ctx, id, "site_import_completed", org, req, time.Now()); err != nil || fresh {
		t.Errorf("a late copy: %v %v, want a no-op", fresh, err)
	}
	var late int
	if err := db.DB().QueryRow(`SELECT count(*) FROM dittofeed_outbox WHERE message_id = $1`, id).Scan(&late); err != nil || late != 0 {
		t.Errorf("a late copy wrote %d outbox rows (%v), want none", late, err)
	}

	m, err := db.GetDittofeedMessage(ctx, id)
	if err != nil || m.TypeKey != "site_import_completed" || m.OrgID != org || m.DeliveredAt != nil {
		t.Fatalf("get: %+v %v", m, err)
	}
	var stored, want map[string]any
	_ = json.Unmarshal(m.Request, &stored)
	_ = json.Unmarshal(req, &want)
	if stored["dedup_key"] != want["dedup_key"] {
		t.Errorf("stored request %s, want %s", m.Request, req)
	}
	if _, err := db.GetDittofeedMessage(ctx, "no-such-key"); err != database.ErrNoSuchDittofeedMessage {
		t.Errorf("unknown key: %v", err)
	}

	// * Only the first claim wins, however many race for it.
	old := time.Now().Add(-time.Hour)
	if list, err := db.ListUndeliveredDittofeedMessages(ctx, time.Now().Add(time.Minute), 10); err != nil || !hasMessage(list, id) {
		t.Errorf("undelivered: %+v %v, want the message", list, err)
	}
	if list, err := db.ListUndeliveredDittofeedMessages(ctx, old, 10); err != nil || hasMessage(list, id) {
		t.Errorf("undelivered before an hour ago: %+v %v, want none", list, err)
	}
	var wins int
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, err := db.ClaimDittofeedMessage(ctx, id, database.DittofeedMessageProduced, time.Now()); err == nil && ok {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Errorf("%d claims won, want exactly 1", wins)
	}
	if m, _ := db.GetDittofeedMessage(ctx, id); m.DeliveredAt == nil || m.Outcome != database.DittofeedMessageProduced {
		t.Errorf("after the claim: %+v", m)
	}
	if list, _ := db.ListUndeliveredDittofeedMessages(ctx, time.Now().Add(time.Minute), 100); hasMessage(list, id) {
		t.Error("a delivered message is still listed as undelivered")
	}
	if _, err := db.DB().Exec(`UPDATE dittofeed_messages SET delivered_at = NOW() - interval '31 days' WHERE message_id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if n, err := db.PurgeDittofeedMessages(ctx, time.Now().Add(-30*24*time.Hour)); err != nil || n < 1 {
		t.Errorf("purge: %d %v", n, err)
	}
	if _, err := db.GetDittofeedMessage(ctx, id); err != database.ErrNoSuchDittofeedMessage {
		t.Errorf("after the purge: %v", err)
	}
}

func hasMessage(list []database.DittofeedMessage, id string) bool {
	for _, m := range list {
		if m.MessageID == id {
			return true
		}
	}
	return false
}

type routeAll struct{}

func (routeAll) HasWave(notifications.NotificationType) bool           { return true }
func (routeAll) RouteViaDittofeed(notifications.NotificationType) bool { return true }

// 🔴 A routed message is stored and written to the outbox, and nothing reaches Iris; a store that fails (here: an
// org id Postgres refuses) produces the message directly instead, so a routing failure never loses an email.
func TestDittofeedChokepointRoutes(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	var produced, lookedUp int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodGet && r.URL.Path == "/internal/v1/events/lookup" {
			lookedUp++
			_, _ = w.Write([]byte(`{"found":false}`))
			return
		}
		produced++
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(iris.CreateEventResponse{EventID: "e1", ReceiptsCreated: 1})
	}))
	t.Cleanup(srv.Close)
	db.SetIrisProducer(iris.New(srv.URL, "secret"))
	db.SetDittofeedRouter(routeAll{})
	t.Cleanup(func() { db.SetDittofeedRouter(nil) })

	org := uuid.NewString()
	key := "site_import_completed:" + uuid.NewString()
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM dittofeed_messages WHERE org_id = $1`, org)
		_, _ = db.DB().Exec(`DELETE FROM dittofeed_outbox WHERE user_id = $1`, org)
	})
	payload := json.RawMessage(`{"domain":"example.com","source":"ga4","source_name":"Google Analytics","range_start":"2026-01-01","range_end":"2026-10-31"}`)
	link, label := "https://pulse.example/sites/s/settings?tab=import", "view_import"
	routedDittofeed := metrics.MessagesRouted.WithLabelValues(string(notifications.SiteImportCompleted), "dittofeed")
	routedRepeat := metrics.MessagesRouted.WithLabelValues(string(notifications.SiteImportCompleted), "repeat")
	dittofeedBefore, repeatBefore := testutil.ToFloat64(routedDittofeed), testutil.ToFloat64(routedRepeat)
	if _, _, err := db.CreateAndFanoutEvent(ctx, org, notifications.SiteImportCompleted, payload, &link, &label,
		iris.ProduceOpts{DedupKey: key}); err != nil {
		t.Fatalf("CreateAndFanoutEvent: %v", err)
	}
	// * The same fact produced again (a notifier's next pass): stored already, so it is a repeat, not a second route.
	// * MUST FAIL ON: a repeat counted as routed to Dittofeed (09-11-2026: the counter read hourly repeats as routes).
	if _, _, err := db.CreateAndFanoutEvent(ctx, org, notifications.SiteImportCompleted, payload, &link, &label,
		iris.ProduceOpts{DedupKey: key}); err != nil {
		t.Fatalf("repeat CreateAndFanoutEvent: %v", err)
	}
	if d, r := testutil.ToFloat64(routedDittofeed)-dittofeedBefore, testutil.ToFloat64(routedRepeat)-repeatBefore; d != 1 || r != 1 {
		t.Errorf("routes moved dittofeed %v, repeat %v; want 1 and 1 (one route, one repeat)", d, r)
	}
	if produced != 0 {
		t.Errorf("a routed message reached Iris %d times, want 0", produced)
	}
	if lookedUp != 1 {
		t.Errorf("a new message asked Iris %d times whether it holds the key, want once", lookedUp)
	}
	m, err := db.GetDittofeedMessage(ctx, key)
	if err != nil {
		t.Fatalf("routed message not stored: %v", err)
	}
	var queued int
	if err := db.DB().QueryRow(`SELECT count(*) FROM dittofeed_outbox WHERE message_id = $1`, key).Scan(&queued); err != nil || queued != 1 {
		t.Errorf("a routed message has %d outbox rows (%v), want 1: its journey must start", queued, err)
	}
	if m.DeliveredAt != nil || m.Outcome != "" {
		t.Errorf("a routed message is stored delivered (%q): only its journey's return may deliver it", m.Outcome)
	}
	var req iris.CreateEventRequest
	if err := json.Unmarshal(m.Request, &req); err != nil || req.TypeKey != string(notifications.SiteImportCompleted) ||
		req.DedupKey == nil || *req.DedupKey != key || req.LinkURL == nil || *req.LinkURL != link || string(req.Payload) == "" {
		t.Errorf("stored request %s: the producer's request, dedup key included", m.Request)
	}

	// * The fallback: the store refuses (org_id is a UUID column), so the message goes straight to Iris.
	if _, _, err := db.CreateAndFanoutEvent(ctx, "not-a-uuid", notifications.SiteImportCompleted, payload, &link, &label,
		iris.ProduceOpts{DedupKey: "site_import_completed:fallback-" + uuid.NewString()}); err != nil {
		t.Fatalf("fallback CreateAndFanoutEvent: %v", err)
	}
	if produced != 1 {
		t.Errorf("a message whose route failed reached Iris %d times, want 1", produced)
	}
}

// 🔴 A fact Iris already holds starts no journey: it is recorded delivered (already_in_iris) with no outbox row and
// nothing produced, its repeat asks Iris nothing, and the message path cannot claim it. A lookup that fails (here: an
// Iris without the route, a 404) routes as before the check existed, so a broken lookup never loses an email.
//
// MUST FAIL ON: an outbox row written for a key Iris holds, a repeat that asks Iris again, a 404 read as "not stored"
// (the broken key would then be recorded instead of routed), or the record left undelivered (the safety net would
// produce it).
func TestDittofeedChokepointSkipsAFactIrisAlreadyHolds(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	held := "site_import_completed:held-" + uuid.NewString()
	broken := "site_import_completed:broken-" + uuid.NewString()
	var mu sync.Mutex
	lookups := map[string]int{}
	var produced int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodGet && r.URL.Path == "/internal/v1/events/lookup" {
			k := r.URL.Query().Get("dedup_key")
			lookups[k]++
			if p := r.URL.Query().Get("product"); p != "pulse" {
				t.Errorf("Iris was asked about product %q, want pulse (the product the produce carries)", p)
			}
			switch k {
			case held:
				_, _ = w.Write([]byte(`{"found":true,"event_id":"e0","type_key":"site_import_completed","created_at":"2026-10-29T01:05:35Z"}`))
			case broken:
				http.NotFound(w, r)
			default:
				_, _ = w.Write([]byte(`{"found":false}`))
			}
			return
		}
		produced++
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(iris.CreateEventResponse{EventID: "e1", ReceiptsCreated: 1})
	}))
	t.Cleanup(srv.Close)
	db.SetIrisProducer(iris.New(srv.URL, "secret"))
	db.SetDittofeedRouter(routeAll{})
	t.Cleanup(func() { db.SetDittofeedRouter(nil) })

	org := uuid.NewString()
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM dittofeed_messages WHERE org_id = $1`, org)
		_, _ = db.DB().Exec(`DELETE FROM dittofeed_outbox WHERE user_id = $1`, org)
	})
	payload := json.RawMessage(`{"domain":"example.com","source":"ga4","source_name":"Google Analytics","range_start":"2026-01-01","range_end":"2026-10-31"}`)
	link, label := "https://pulse.example/sites/s/settings?tab=import", "view_import"
	produce := func(key string) {
		t.Helper()
		if _, _, err := db.CreateAndFanoutEvent(ctx, org, notifications.SiteImportCompleted, payload, &link, &label,
			iris.ProduceOpts{DedupKey: key}); err != nil {
			t.Fatalf("CreateAndFanoutEvent %s: %v", key, err)
		}
	}
	outboxRows := func(key string) int {
		t.Helper()
		var n int
		if err := db.DB().QueryRow(`SELECT count(*) FROM dittofeed_outbox WHERE message_id = $1`, key).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	routedHeld := metrics.MessagesRouted.WithLabelValues(string(notifications.SiteImportCompleted), "already_in_iris")
	found := metrics.DittofeedIrisLookups.WithLabelValues("found")
	failed := metrics.DittofeedIrisLookups.WithLabelValues("error")
	routedBefore, foundBefore, failedBefore := testutil.ToFloat64(routedHeld), testutil.ToFloat64(found), testutil.ToFloat64(failed)

	// * Held: the first pass records it, the repeat (the notifier's next pass) settles locally.
	produce(held)
	produce(held)
	if d := testutil.ToFloat64(routedHeld) - routedBefore; d != 2 {
		t.Errorf("route already_in_iris moved by %v, want 2 (the first pass and its repeat)", d)
	}
	if d := testutil.ToFloat64(found) - foundBefore; d != 1 {
		t.Errorf("lookups found moved by %v, want 1", d)
	}
	if lookups[held] != 1 {
		t.Errorf("Iris was asked about the held key %d times, want once (the repeat settles on the row)", lookups[held])
	}
	if n := outboxRows(held); n != 0 {
		t.Errorf("a key Iris holds wrote %d outbox rows, want none (no journey)", n)
	}
	m, err := db.GetDittofeedMessage(ctx, held)
	if err != nil || m.Outcome != database.DittofeedMessageAlreadyInIris || m.DeliveredAt == nil {
		t.Fatalf("held: %+v %v, want delivered with outcome already_in_iris", m, err)
	}
	if list, err := db.ListUndeliveredDittofeedMessages(ctx, time.Now().Add(time.Minute), 100); err != nil || hasMessage(list, held) {
		t.Errorf("the held message is listed undelivered (%v): the safety net would produce it", err)
	}
	if ok, err := db.ClaimDittofeedMessage(ctx, held, database.DittofeedMessageProduced, time.Now()); err != nil || ok {
		t.Errorf("the message path claimed the held message: %v %v", ok, err)
	}

	// * Broken lookup: routed exactly as before the check.
	produce(broken)
	if d := testutil.ToFloat64(failed) - failedBefore; d != 1 {
		t.Errorf("lookups error moved by %v, want 1", d)
	}
	if n := outboxRows(broken); n != 1 {
		t.Errorf("a failed lookup wrote %d outbox rows, want 1 (routed as before)", n)
	}
	if m, err := db.GetDittofeedMessage(ctx, broken); err != nil || m.DeliveredAt != nil || m.Outcome != "" {
		t.Errorf("broken: %+v %v, want stored undelivered", m, err)
	}
	if produced != 0 {
		t.Errorf("Iris got %d produces, want none (the held key is in Iris; the broken one waits for its journey)", produced)
	}
}
