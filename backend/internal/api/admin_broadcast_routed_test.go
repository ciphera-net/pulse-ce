//go:build !community

package api

// A Warden broadcast through Dittofeed (13-11-2026, ruling: every Pulse email goes through it). The handler
// stores ONE routed send per broadcast and answers with the planned numbers; RoutedBroadcastSender makes the one Iris
// call when the journey hands it back, and writes the same audit rows as the direct path.
//
// Integration; self-skips without TEST_DATABASE_URL. Selected in CI by
// ci/selectors/test/integration/internal/api/broadcast-routing.txt.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/notifications"
	"github.com/gin-gonic/gin"
)

// routeBroadcasts releases every wave, as production does since Wave 5 is on.
type routeBroadcasts struct{}

func (routeBroadcasts) HasWave(notifications.NotificationType) bool           { return true }
func (routeBroadcasts) RouteViaDittofeed(notifications.NotificationType) bool { return true }

// routeBroadcastsThrough turns the routed path on for one test and takes it, and every broadcast the test stored,
// away again.
func routeBroadcastsThrough(t *testing.T, db *database.Client, stub *broadcastIrisStub) {
	t.Helper()
	db.SetDittofeedRouter(routeBroadcasts{})
	db.SetRoutedSender(database.SendSystemBroadcast, RoutedBroadcastSender(db, stub.client))
	started := time.Now().Add(-time.Minute)
	t.Cleanup(func() {
		db.SetRoutedSender(database.SendSystemBroadcast, nil)
		db.SetDittofeedRouter(nil)
		_, _ = db.DB().Exec(`DELETE FROM dittofeed_outbox WHERE user_id = $1 AND created_at >= $2`,
			database.SystemBroadcastUserID, started)
		_, _ = db.DB().Exec(`DELETE FROM dittofeed_messages WHERE org_id = $1 AND created_at >= $2`,
			database.SystemBroadcastUserID, started)
	})
}

// storedBroadcastFor finds the routed broadcast this test stored, by an organisation it addressed.
func storedBroadcastFor(t *testing.T, db *database.Client, orgID string) []string {
	t.Helper()
	rows, err := db.DB().Query(`SELECT message_id FROM dittofeed_messages
		WHERE type_key = $1 AND org_id = $2 AND request -> 'request' -> 'org_ids' @> jsonb_build_array($3::text)`,
		string(database.SendSystemBroadcast), database.SystemBroadcastUserID, orgID)
	if err != nil {
		t.Fatalf("stored broadcast query: %v", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan: %v", err)
		}
		ids = append(ids, id)
	}
	return ids
}

// 🔴 Routed, the handler answers with what the send WILL reach and sends nothing; the stored message is the whole
// request; handed back, Iris gets exactly the request the direct path would have made, once, and every reached
// organisation gets its audit row.
//
// MUST FAIL ON: an Iris call before the hand-back (a broadcast sent twice, or sent around Dittofeed), a routed answer
// that reports reach it cannot know (recipients from nowhere), a second Iris call from a second hand-back, or a routed
// broadcast that leaves no audit record.
func TestAdminBroadcast_RoutedAnswersThePlanAndSendsOnceWhenHandedBack(t *testing.T) {
	db := dbtesting.OpenDB(t)
	stub := newBroadcastIrisStub(t)
	routeBroadcastsThrough(t, db, stub)

	var orgIDs []string
	wantRecipients := 0
	for _, members := range []int{2, 1} {
		orgID := dbtesting.SeedOrg(t, db)
		for j := 0; j < members; j++ {
			dbtesting.SeedOrgMember(t, db, orgID, "owner")
		}
		stub.perOrg[orgID] = members
		wantRecipients += members
		orgIDs = append(orgIDs, orgID)
	}

	code, got, raw := postBroadcastRaw(t, db, stub, "system_announcement", orgIDs, nil, testBroadcastOperator)
	if code != http.StatusCreated {
		t.Fatalf("status = %d (%s), want 201", code, raw)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil || string(keys["routed"]) != "true" {
		t.Fatalf("routed = %s (%v), want true on a routed answer: %s", keys["routed"], err, raw)
	}
	if got.Sent != len(orgIDs) || got.Total != len(orgIDs) || got.Recipients != wantRecipients || len(got.Failed) != 0 {
		t.Errorf("answer sent/total/recipients/failed = %d/%d/%d/%v, want the plan %d/%d/%d/[]",
			got.Sent, got.Total, got.Recipients, got.Failed, len(orgIDs), len(orgIDs), wantRecipients)
	}
	if calls, _ := stub.captured(); calls != 0 {
		t.Fatalf("iris saw %d broadcast calls before the hand-back, want 0", calls)
	}

	ids := storedBroadcastFor(t, db, orgIDs[0])
	if len(ids) != 1 {
		t.Fatalf("stored broadcasts for this test: %v, want exactly one", ids)
	}
	ctx := context.Background()
	m, err := db.GetDittofeedMessage(ctx, ids[0])
	if err != nil {
		t.Fatalf("read the stored broadcast: %v", err)
	}
	if !strings.HasPrefix(m.MessageID, string(database.SendSystemBroadcast)+":") || m.DeliveredAt != nil {
		t.Errorf("stored message %s (delivered %v): want a system_broadcast id, undelivered", m.MessageID, m.DeliveredAt)
	}
	var event, user string
	if err := db.DB().QueryRow(`SELECT event, user_id FROM dittofeed_outbox WHERE message_id = $1`, m.MessageID).
		Scan(&event, &user); err != nil || event != string(database.SendSystemBroadcast) || user != database.SystemBroadcastUserID {
		t.Errorf("outbox row: event %q user %q (%v), want the send key and the broadcasts' user", event, user, err)
	}
	var n int
	if err := db.DB().QueryRow(`SELECT count(*) FROM org_audit_log WHERE org_id = ANY($1::uuid[]) AND action = 'org.broadcast_sent'`,
		"{"+strings.Join(orgIDs, ",")+"}").Scan(&n); err != nil || n != 0 {
		t.Errorf("%d audit rows (%v) before the hand-back, want 0: nothing has been sent yet", n, err)
	}

	// * The hand-back, as the message path takes it: claim, then produce. The sender makes the call.
	if claimed, err := db.ClaimDittofeedMessage(ctx, m.MessageID, database.DittofeedMessageProduced, time.Now()); err != nil || !claimed {
		t.Fatalf("claim: %v %v", claimed, err)
	}
	if err := db.ProduceRoutedMessage(ctx, m); err != nil {
		t.Fatalf("ProduceRoutedMessage: %v", err)
	}
	calls, wire := stub.captured()
	if calls != 1 {
		t.Fatalf("iris saw %d broadcast calls after the hand-back, want exactly 1", calls)
	}
	if wire.Kind != "announcement" || wire.Title != "Scheduled API deprecation" ||
		wire.Body != "The v0 export endpoint retires on 1 October." {
		t.Errorf("iris received kind %q title %q body %q: want the operator's announcement", wire.Kind, wire.Title, wire.Body)
	}
	for _, orgID := range orgIDs {
		var recorded int
		if err := db.DB().QueryRow(`SELECT (payload->>'recipients')::int FROM org_audit_log
			WHERE org_id = $1 AND action = 'org.broadcast_sent' AND actor_id = $2`, orgID, testBroadcastOperator).
			Scan(&recorded); err != nil {
			t.Fatalf("org %s: no org.broadcast_sent row attributed to the operator after the hand-back: %v", orgID, err)
		}
		if want := stub.perOrg[orgID]; recorded != want {
			t.Errorf("org %s audit row records %d recipients, want its own %d", orgID, recorded, want)
		}
	}

	// * A second hand-back of the same message finds it claimed: Iris is not asked again.
	if claimed, err := db.ClaimDittofeedMessage(ctx, m.MessageID, database.DittofeedMessageFallback, time.Now()); err != nil || claimed {
		t.Errorf("a second claim answered %v (%v), want false: the safety net would send the broadcast again", claimed, err)
	}
	if calls, _ := stub.captured(); calls != 1 {
		t.Errorf("iris saw %d broadcast calls, want still 1", calls)
	}
}

// postBroadcastContent posts a broadcast with the given payload, for the content refusals.
func postBroadcastContent(t *testing.T, db *database.Client, stub *broadcastIrisStub, typ string, orgIDs []string, payload map[string]any) (int, string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/internal/admin/notifications/broadcast", AdminBroadcastNotificationHandler(db, stub.client))
	p, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	body, err := json.Marshal(map[string]any{"type": typ, "payload": json.RawMessage(p), "org_ids": orgIDs})
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/internal/admin/notifications/broadcast", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(OperatorIDHeader, testBroadcastOperator)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	var out struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out.Error
}

// 🔴 What Iris would refuse is refused before anything is stored. Routed, Iris's refusal would come seconds later with
// nobody waiting for it, and the broadcast can never be sent again from there.
//
// MUST FAIL ON: an over-long or empty title or body, or a window that ends before it starts, stored as a routed
// broadcast (or sent), or refused with anything but the reason Iris would give.
func TestAdminBroadcast_RefusesWhatIrisWouldBeforeRouting(t *testing.T) {
	db := dbtesting.OpenDB(t)
	stub := newBroadcastIrisStub(t)
	routeBroadcastsThrough(t, db, stub)
	orgID := dbtesting.SeedOrg(t, db)
	dbtesting.SeedOrgMember(t, db, orgID, "owner")
	stub.perOrg[orgID] = 1

	start := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, typ string
		payload   map[string]any
		want      string
	}{
		{"a title of 201 characters", "system_announcement",
			map[string]any{"title": strings.Repeat("é", 201), "body": "Body."}, "title is longer than 200 characters"},
		{"a title of spaces", "system_announcement",
			map[string]any{"title": "   ", "body": "Body."}, "title is required"},
		{"a body of 4001 characters", "system_announcement",
			map[string]any{"title": "Title", "body": strings.Repeat("a", 4001)}, "body is longer than 4000 characters"},
		{"an empty body", "system_announcement",
			map[string]any{"title": "Title", "body": ""}, "body is required"},
		{"a window that ends when it starts", "system_maintenance",
			map[string]any{"title": "Title", "body": "Body.", "starts_at": start, "ends_at": start}, "ends_at must be after starts_at"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, reason := postBroadcastContent(t, db, stub, tc.typ, []string{orgID}, tc.payload)
			if code != http.StatusBadRequest || reason != tc.want {
				t.Errorf("answered %d %q, want 400 %q", code, reason, tc.want)
			}
		})
	}
	// * 200 characters exactly is Iris's limit, not past it: it is routed.
	code, reason := postBroadcastContent(t, db, stub, "system_announcement", []string{orgID},
		map[string]any{"title": strings.Repeat("é", 200), "body": "Body."})
	if code != http.StatusCreated {
		t.Errorf("a title of exactly 200 characters answered %d %q, want 201", code, reason)
	}
	if ids := storedBroadcastFor(t, db, orgID); len(ids) != 1 {
		t.Errorf("stored broadcasts: %v, want only the one with the 200-character title", ids)
	}
	if calls, _ := stub.captured(); calls != 0 {
		t.Errorf("iris saw %d broadcast calls, want 0: refused ones never go, and the routed one waits", calls)
	}
}

// The direct answer (no Dittofeed, or its wave not released) says so: `routed` is always present, false here, so a
// console never has to tell an absent key from a direct send.
func TestAdminBroadcast_DirectAnswerSaysItWasNotRouted(t *testing.T) {
	db := dbtesting.OpenDB(t)
	stub := newBroadcastIrisStub(t)
	orgID := dbtesting.SeedOrg(t, db)
	dbtesting.SeedOrgMember(t, db, orgID, "owner")
	stub.perOrg[orgID] = 1

	code, got, raw := postBroadcastRaw(t, db, stub, "system_announcement", []string{orgID}, nil, testBroadcastOperator)
	if code != http.StatusCreated || got.Recipients != 1 {
		t.Fatalf("status %d recipients %d (%s), want 201 and 1", code, got.Recipients, raw)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil || string(keys["routed"]) != "false" {
		t.Errorf("routed = %s (%v), want false on a direct answer: %s", keys["routed"], err, raw)
	}
	if calls, _ := stub.captured(); calls != 1 {
		t.Errorf("iris saw %d broadcast calls, want 1", calls)
	}
}
