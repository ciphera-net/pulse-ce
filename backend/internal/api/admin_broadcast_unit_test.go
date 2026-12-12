//go:build !community

package api

// Unit tests (no database) for the routed broadcast's two pure parts: the refusal that mirrors Iris's, and the
// routed sender. The handler's routed path against real Postgres is admin_broadcast_routed_test.go.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/iris"
)

// 🔴 The refusal must say no exactly where Iris says no (internal/api/broadcasts.go validateBroadcast): runes not
// bytes, after trimming, and a window that does not end after it starts.
//
// MUST FAIL ON: a limit counted in bytes (an accented title of 200 characters refused), an off-by-one at either limit,
// whitespace accepted as content, or an equal start and end accepted.
func TestBroadcastRefusalMatchesIris(t *testing.T) {
	start := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	later := start.Add(time.Hour)
	for _, tc := range []struct {
		name, title, body string
		startsAt, endsAt  *time.Time
		want              string
	}{
		{"a plain announcement", "Title", "Body.", nil, nil, ""},
		{"200 accented characters (400 bytes)", strings.Repeat("é", 200), "Body.", nil, nil, ""},
		{"201 characters", strings.Repeat("a", 201), "Body.", nil, nil, "title is longer than 200 characters"},
		{"200 characters with spaces around", "  " + strings.Repeat("a", 200) + "  ", "Body.", nil, nil, ""},
		{"an empty title", "", "Body.", nil, nil, "title is required"},
		{"a title of spaces", " \t ", "Body.", nil, nil, "title is required"},
		{"4000 characters of body", "Title", strings.Repeat("ü", 4000), nil, nil, ""},
		{"4001 characters of body", "Title", strings.Repeat("a", 4001), nil, nil, "body is longer than 4000 characters"},
		{"a body of newlines", "Title", "\n\n", nil, nil, "body is required"},
		{"a window", "Title", "Body.", &start, &later, ""},
		{"a window that ends as it starts", "Title", "Body.", &start, &start, "ends_at must be after starts_at"},
		{"a window that ends before it starts", "Title", "Body.", &later, &start, "ends_at must be after starts_at"},
		{"a start only", "Title", "Body.", &start, nil, ""},
	} {
		if got := broadcastRefusal(tc.title, tc.body, tc.startsAt, tc.endsAt); got != tc.want {
			t.Errorf("%s: refusal %q, want %q", tc.name, got, tc.want)
		}
	}
}

type fakeBroadcaster struct {
	calls int
	got   *iris.AdminBroadcastRequest
	resp  *iris.AdminBroadcastResponse
	err   error
}

func (f *fakeBroadcaster) AdminBroadcast(_ context.Context, req *iris.AdminBroadcastRequest) (*iris.AdminBroadcastResponse, error) {
	f.calls++
	f.got = req
	return f.resp, f.err
}

type auditRow struct{ org, actor, action string }

type fakeAuditor struct{ rows []auditRow }

func (f *fakeAuditor) InsertAuditLog(_ context.Context, orgID string, actorID *string, _ *string, action, _ string, _ interface{}) error {
	f.rows = append(f.rows, auditRow{orgID, *actorID, action})
	return nil
}

// 🔴 Handed back, the routed sender makes the stored Iris request unchanged, once, and writes the direct path's audit
// rows: one per reached organisation, one per (person, organisation) of the direct leg. When Iris does not take it,
// it says so and records nothing.
//
// MUST FAIL ON: a request rebuilt differently from what the handler stored, no audit rows (a routed broadcast with no
// record), audit rows for an Iris failure, or a decode failure swallowed.
func TestRoutedBroadcastSenderSendsTheStoredRequestAndAudits(t *testing.T) {
	const operator = "9b1c5a44-7d10-4b6e-9d3a-2f8e6c0a1b2d"
	ends := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	stored := routedBroadcast{
		Type: "system_maintenance",
		Request: iris.AdminBroadcastRequest{
			Kind: "maintenance", Title: "Database upgrade", Body: "A short pause in the dashboard.", Audience: "customer",
			OrgIDs: []string{"org-a", "org-b"}, UserIDs: []string{"user-1"}, OperatorID: operator, EndsAt: &ends,
		},
		OrgsByUser: map[string][]string{"user-1": {"org-c", "org-d"}},
	}
	raw, err := json.Marshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	m := &database.DittofeedMessage{MessageID: "system_broadcast:test", TypeKey: string(database.SendSystemBroadcast),
		OrgID: database.SystemBroadcastUserID, Request: raw}

	ic := &fakeBroadcaster{resp: &iris.AdminBroadcastResponse{AnnouncementID: "ann-1",
		Orgs: []iris.AdminBroadcastOrgResult{{OrgID: "org-a", ReceiptsCreated: 2}, {OrgID: "org-b", ReceiptsCreated: 1}}}}
	db := &fakeAuditor{}
	if err := RoutedBroadcastSender(db, ic)(context.Background(), m); err != nil {
		t.Fatalf("send: %v", err)
	}
	if ic.calls != 1 {
		t.Fatalf("iris calls = %d, want 1", ic.calls)
	}
	want, _ := json.Marshal(stored.Request)
	got, _ := json.Marshal(ic.got)
	if string(got) != string(want) {
		t.Errorf("iris got %s\nwant the stored request %s", got, want)
	}
	wantRows := []auditRow{
		{"org-a", operator, "org.broadcast_sent"}, {"org-b", operator, "org.broadcast_sent"},
		{"org-c", operator, "org.user_notified"}, {"org-d", operator, "org.user_notified"},
	}
	if len(db.rows) != len(wantRows) {
		t.Fatalf("audit rows %v, want %v", db.rows, wantRows)
	}
	for i := range wantRows {
		if db.rows[i] != wantRows[i] {
			t.Errorf("audit row %d = %v, want %v", i, db.rows[i], wantRows[i])
		}
	}

	// * Iris does not take it: an error naming the message, and no record of a broadcast that did not happen.
	failing := &fakeBroadcaster{err: errors.New("iris unreachable")}
	db = &fakeAuditor{}
	if err := RoutedBroadcastSender(db, failing)(context.Background(), m); err == nil || !strings.Contains(err.Error(), m.MessageID) {
		t.Errorf("an Iris failure answered %v, want an error naming %s", err, m.MessageID)
	}
	if len(db.rows) != 0 {
		t.Errorf("an Iris failure wrote audit rows %v, want none", db.rows)
	}

	// * A request that does not decode never reaches Iris.
	broken := &fakeBroadcaster{}
	if err := RoutedBroadcastSender(&fakeAuditor{}, broken)(context.Background(),
		&database.DittofeedMessage{MessageID: "system_broadcast:bad", Request: json.RawMessage(`{"request":`)}); err == nil || broken.calls != 0 {
		t.Errorf("a broken request answered %v with %d Iris calls, want an error and none", err, broken.calls)
	}
}
