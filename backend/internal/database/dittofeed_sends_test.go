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

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/iris"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// The routed sends (plan "The four direct billing emails through Dittofeed", 09-11-2026) against the migrated
// schema: RouteSend's answers and the rows it writes, and a routed send handed to its sender instead of Iris.

type routeNone struct{}

func (routeNone) HasWave(notifications.NotificationType) bool           { return true }
func (routeNone) RouteViaDittofeed(notifications.NotificationType) bool { return false }

// 🔴 A routed send waits for its journey: the first ask stores it and writes ONE outbox row (event the send key, user
// the workspace) and answers "do not send"; a repeat writes nothing more and still waits; once it is handed back the
// answer is "send now". A send that does not move (no router, its wave not released, no sender for its key) and a
// route that fails all answer "send now" and store nothing, so a routing failure never loses an email.
//
// MUST FAIL ON: a routed send answered "send now" before it is handed back (it would go out twice), a second outbox
// row (a second journey run), a key with no sender routed (nothing could deliver it), or a failed store answered
// "wait" (nothing would ever send it).
func TestDittofeedRouteSend(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	var mu sync.Mutex
	var irisCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		irisCalls++
		mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	db.SetIrisProducer(iris.New(srv.URL, "secret"))

	key := database.SendInvoiceEmail
	org := uuid.NewString()
	var sent []string
	db.SetRoutedSender(key, func(_ context.Context, m *database.DittofeedMessage) error {
		sent = append(sent, m.MessageID)
		return nil
	})
	t.Cleanup(func() {
		db.SetRoutedSender(key, nil)
		db.SetDittofeedRouter(nil)
		_, _ = db.DB().Exec(`DELETE FROM dittofeed_messages WHERE org_id = $1`, org)
		_, _ = db.DB().Exec(`DELETE FROM dittofeed_outbox WHERE user_id = $1`, org)
	})
	req := json.RawMessage(`{"invoice_id":"inv-1"}`)
	newID := func(k notifications.NotificationType) string { return string(k) + ":" + uuid.NewString() }
	rows := func(id string) (messages, outbox int) {
		t.Helper()
		if err := db.DB().QueryRow(`SELECT count(*) FROM dittofeed_messages WHERE message_id = $1`, id).Scan(&messages); err != nil {
			t.Fatal(err)
		}
		if err := db.DB().QueryRow(`SELECT count(*) FROM dittofeed_outbox WHERE message_id = $1`, id).Scan(&outbox); err != nil {
			t.Fatal(err)
		}
		return messages, outbox
	}

	for _, tc := range []struct {
		name   string
		router database.DittofeedRouter
		key    notifications.NotificationType
	}{
		{"no router", nil, key},
		{"its wave not released", routeNone{}, key},
		{"no sender for its key", routeAll{}, database.SendPaymentFailedEmail},
	} {
		db.SetDittofeedRouter(tc.router)
		id := newID(tc.key)
		if !db.RouteSend(ctx, tc.key, org, id, req) {
			t.Errorf("%s: answered wait, want send now", tc.name)
		}
		if m, o := rows(id); m != 0 || o != 0 {
			t.Errorf("%s: stored %d messages and %d outbox rows, want none", tc.name, m, o)
		}
	}

	db.SetDittofeedRouter(routeAll{})
	id := newID(key)
	if db.RouteSend(ctx, key, org, id, req) {
		t.Fatal("a routed send answered send now before its journey handed it back")
	}
	if m, o := rows(id); m != 1 || o != 1 {
		t.Fatalf("routed: %d messages and %d outbox rows, want one of each", m, o)
	}
	var event, user string
	if err := db.DB().QueryRow(`SELECT event, user_id FROM dittofeed_outbox WHERE message_id = $1`, id).Scan(&event, &user); err != nil ||
		event != string(key) || user != org {
		t.Errorf("outbox row: event %q user %q (%v), want the send key and the workspace", event, user, err)
	}
	m, err := db.GetDittofeedMessage(ctx, id)
	if err != nil {
		t.Fatalf("routed send not stored: %v", err)
	}
	var stored struct {
		InvoiceID string `json:"invoice_id"`
	}
	if err := json.Unmarshal(m.Request, &stored); err != nil || stored.InvoiceID != "inv-1" || m.TypeKey != string(key) ||
		m.OrgID != org || m.DeliveredAt != nil {
		t.Errorf("stored %+v (request %s): want the send key, the workspace, the request, undelivered", m, m.Request)
	}
	if db.RouteSend(ctx, key, org, id, req) {
		t.Error("asked again while waiting: answered send now")
	}
	if _, o := rows(id); o != 1 {
		t.Errorf("a second ask left %d outbox rows, want 1: a second row starts a second journey run", o)
	}
	if claimed, err := db.ClaimDittofeedMessage(ctx, id, database.DittofeedMessageProduced, time.Now()); err != nil || !claimed {
		t.Fatalf("claim: %v %v", claimed, err)
	}
	if !db.RouteSend(ctx, key, org, id, req) {
		t.Error("handed back: still answered wait, so the sweep would never retry a failed send")
	}

	// * A store that fails (org_id is a UUID column) sends directly.
	if !db.RouteSend(ctx, key, "not-a-uuid", newID(key), req) {
		t.Error("a failed store answered wait: nothing would ever send it")
	}

	// * Delivery: the sender registered for the key sends it; Iris is not asked to produce an event.
	if err := db.ProduceRoutedMessage(ctx, m); err != nil {
		t.Fatalf("ProduceRoutedMessage: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sent) != 1 || sent[0] != id || irisCalls != 0 {
		t.Errorf("delivery: sender got %v, Iris called %d times; want the sender once and Iris never", sent, irisCalls)
	}
}
