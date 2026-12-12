//go:build community && !paid

package database

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// TestCommunityFreeDropsEveryNotification: the free Community Edition sends no email (ruled 10-12-2026), so
// the chokepoint drops a notification instead of spooling it for a sender that will never exist. It answers as a
// spooled produce does, with no error, and writes nothing: this client has no database, so any write (the outbox's
// INSERT) would fail the call. A malformed payload is still refused first, as in every edition, so a producer's bug
// shows in this build too.
//
// MUTATION CHECK: remove the edition.PaidFeatures return in produceToIris and the drop reaches SpoolIrisProduce on a
// client without a database, which fails here.
func TestCommunityFreeDropsEveryNotification(t *testing.T) {
	c := &Client{}
	org := "33333333-3333-4333-8333-333333333333"
	payload := json.RawMessage(`{"user_id":"11111111-1111-4111-8111-111111111111","new_role":"admin","previous_role":"member","changed_on":"2026-12-10"}`)
	id, receipts, err := func() (id string, receipts int, err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("the chokepoint touched the database: %v", r)
			}
		}()
		return c.CreateAndFanoutEvent(context.Background(), org, notifications.TeamRoleChanged, payload, nil, nil,
			messaging.ProduceOpts{Recipients: []messaging.Subject{{SubjectType: messaging.SubjectTypeUser,
				SubjectRef: "11111111-1111-4111-8111-111111111111"}}})
	}()
	if err != nil || id != "" || receipts != 0 {
		t.Fatalf("CreateAndFanoutEvent in the free edition = %q, %d, %v; want it dropped: \"\", 0, nil", id, receipts, err)
	}
	if _, _, err := c.CreateAndFanoutEvent(context.Background(), org, notifications.TeamRoleChanged,
		json.RawMessage(`{"new_role":42}`), nil, nil, messaging.ProduceOpts{}); err == nil {
		t.Error("a malformed payload was accepted: the free edition must still refuse it before dropping")
	}
}
