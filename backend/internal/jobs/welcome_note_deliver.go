//go:build !community

package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// The welcome note (plan an internal note, copy round 7, E2, 06-11-2026):
// a personal welcome, two hours after a workspace's first owner joined, asked for by Dittofeed's welcome journey
// through the lifecycle message path. Iris holds the words (lifecycle_welcome_note); this decides whether it goes.

const (
	// welcomeNoteAfter is how long after the first owner joined the note may go: far enough from the sign-up code,
	// early enough to catch a stalled setup.
	welcomeNoteAfter = 2 * time.Hour
)

// WelcomeNoteNotBefore is the welcome note's floor (LifecycleMessageRules.WelcomeNotBefore): a workspace whose owner
// joined before the note shipped never gets it (every lifecycle type's NOT_BEFORE discipline: no backfill). A
// constant rather than a setting, as IntegrationEmailsNotBefore: it is the same instant in every environment.
var WelcomeNoteNotBefore = time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)

// welcomeStore is what the welcome note's delivery reads.
type welcomeStore interface {
	GetFirstOwner(ctx context.Context, orgID string) (*database.FirstOwner, error)
}

// deliverWelcomeNote re-checks the workspace's first owner, the floor and the two hours, and produces the note to
// that person, once per workspace (welcomeNoteDedupKey). The slack keeps a journey that wakes at the boundary on
// time (lifecycleBoundarySlack).
//
// 🔑 The note is for people new to Pulse (decided 06-12-2026), so it skips a first owner who was already in another
// workspace before this one (SkipNotNew): until then every new workspace sent it, and someone who has used Pulse for
// months and opened another team got "Welcome to Pulse" from the founder again. Iris's dedup key cannot catch that:
// it is per workspace, and deleting a workspace erases its events, the key with them.
func deliverWelcomeNote(ctx context.Context, store lifecycleMessageStore, floor time.Time, m LifecycleMessage, now time.Time) (LifecycleDelivery, error) {
	if floor.IsZero() {
		return deliverySkipped(SkipNotConfigured)
	}
	o, err := store.GetFirstOwner(ctx, m.OrganizationID)
	if err != nil {
		return LifecycleDelivery{}, err
	}
	switch {
	case o == nil:
		return deliverySkipped(SkipNoLongerTrue)
	case o.InEarlierTeam:
		return deliverySkipped(SkipNotNew)
	case o.JoinedAt.Before(floor):
		return deliverySkipped(SkipBeforeFloor)
	case o.JoinedAt.After(now.Add(lifecycleBoundarySlack).Add(-welcomeNoteAfter)):
		return deliverySkipped(SkipTooEarly)
	}
	return deliveryProduced(produceLifecycleWelcomeNote(ctx, store, m.OrganizationID, *o))
}

// produceLifecycleWelcomeNote produces the welcome note, addressed to the first owner only: it is one person
// welcoming the person who signed up, and a teammate invited in the first two hours did not sign up. No link: the
// note's one link (the docs' getting-started page) is Iris's fixed address, never the producer's.
func produceLifecycleWelcomeNote(ctx context.Context, db lifecycleProducer, orgID string, o database.FirstOwner) error {
	payload, err := json.Marshal(notifications.LifecycleWelcomeNotePayload{JoinedAt: o.JoinedAt.UTC().Format(time.RFC3339)})
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	_, _, err = db.CreateAndFanoutEvent(ctx, orgID, notifications.LifecycleWelcomeNote, payload, nil, nil,
		messaging.ProduceOpts{
			DedupKey:   welcomeNoteDedupKey(orgID),
			Recipients: []messaging.Subject{{SubjectType: "ciphera_user", SubjectRef: o.UserID}},
		})
	return err
}

// welcomeNoteDedupKey makes the welcome note exactly-once per workspace in Iris, however often it is asked for.
func welcomeNoteDedupKey(orgID string) string {
	return "lifecycle_welcome_note:" + orgID
}
