//go:build !community

package jobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// The welcome note (copy round 7, E2): to the workspace's first owner, two hours after they joined, once per
// workspace, never for a sign-up before the floor, and only when that person is new to Pulse (06-12-2026).
func TestDeliverWelcomeNote(t *testing.T) {
	joined := deliverNow.Add(-3 * time.Hour)
	note := LifecycleMessage{Type: notifications.LifecycleWelcomeNote}
	s := &deliverStore{first: &database.FirstOwner{UserID: "user-1", JoinedAt: joined}}
	d := deliver(t, s, featurestest.New(), deliverRules(), note)
	if !d.Produced || len(s.produced) != 1 {
		t.Fatalf("an owner who joined 3 hours ago: delivery %+v produced %+v", d, s.produced)
	}
	e := s.produced[0]
	if e.typ != notifications.LifecycleWelcomeNote || e.dedupKey != "lifecycle_welcome_note:org-1" || e.toOwner != "user-1" {
		t.Errorf("event = %+v: the note's type, one per workspace, to the first owner", e)
	}
	if e.link != "" || e.label != "" || e.siteID != "" {
		t.Errorf("event = %+v: no link, label or site (the note's one link is Iris's fixed address)", e)
	}
	if e.payload["joined_at"] != "2026-11-05T09:00:00Z" || len(e.payload) != 1 {
		t.Errorf("payload = %v, want joined_at alone", e.payload)
	}
	if err := notifications.ValidatePayload(e.typ, mustJSON(t, e.payload)); err != nil {
		t.Errorf("the payload does not match pulse.lifecycle_welcome_note.v1: %v", err)
	}
	for _, tc := range []struct {
		name   string
		first  *database.FirstOwner
		rules  func(*LifecycleMessageRules)
		flags  func(*featurestest.Fake)
		reason string
	}{
		{"no owner", nil, nil, nil, SkipNoLongerTrue},
		// * The note is for people new to Pulse (decided 06-12-2026): someone already in another workspace who opened
		// this one gets none, however long ago they joined it.
		{"already in another workspace", &database.FirstOwner{UserID: "user-1", JoinedAt: joined, InEarlierTeam: true}, nil, nil, SkipNotNew},
		{"already in another workspace, inside the two hours", &database.FirstOwner{UserID: "user-1", JoinedAt: deliverNow.Add(-time.Hour), InEarlierTeam: true}, nil, nil, SkipNotNew},
		{"joined an hour ago", &database.FirstOwner{UserID: "user-1", JoinedAt: deliverNow.Add(-time.Hour)}, nil, nil, SkipTooEarly},
		{"two minutes short of two hours", &database.FirstOwner{UserID: "user-1", JoinedAt: deliverNow.Add(-2*time.Hour + 2*time.Minute)}, nil, nil, SkipTooEarly},
		{"joined before the floor", &database.FirstOwner{UserID: "user-1", JoinedAt: deliverFloor.Add(-time.Hour)}, nil, nil, SkipBeforeFloor},
		{"no floor", &database.FirstOwner{UserID: "user-1", JoinedAt: joined},
			func(r *LifecycleMessageRules) { r.WelcomeNotBefore = time.Time{} }, nil, SkipNotConfigured},
		{"its switch", &database.FirstOwner{UserID: "user-1", JoinedAt: joined}, nil,
			func(f *featurestest.Fake) { f.Set(features.LifecycleWelcomeDisabled, true) }, SkipKillSwitch},
		{"the umbrella", &database.FirstOwner{UserID: "user-1", JoinedAt: joined}, nil,
			func(f *featurestest.Fake) { f.Set(features.CustomerEmailDisabled, true) }, SkipKillSwitch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rules := deliverRules()
			if tc.rules != nil {
				tc.rules(&rules)
			}
			flags := featurestest.New()
			if tc.flags != nil {
				tc.flags(flags)
			}
			s := &deliverStore{first: tc.first}
			wantSkipped(t, deliver(t, s, flags, rules, note), s, tc.reason)
		})
	}
	// * Exactly two hours is on time, and so is a wake one minute short of them (lifecycleBoundarySlack).
	for _, ago := range []time.Duration{2 * time.Hour, 2*time.Hour - time.Minute} {
		s := &deliverStore{first: &database.FirstOwner{UserID: "user-1", JoinedAt: deliverNow.Add(-ago)}}
		if d := deliver(t, s, featurestest.New(), deliverRules(), note); !d.Produced {
			t.Errorf("an owner who joined %s ago: %+v", ago, d)
		}
	}
	// * Another type's switch does not stop the note.
	flags := featurestest.New()
	flags.Set(features.LifecycleInstallStalledDisabled, true)
	s = &deliverStore{first: &database.FirstOwner{UserID: "user-1", JoinedAt: joined}}
	if d := deliver(t, s, flags, deliverRules(), note); !d.Produced {
		t.Errorf("install-stalled's switch stopped the welcome note: %+v", d)
	}
	if _, err := DeliverLifecycleMessage(context.Background(), &deliverStore{missing: true}, featurestest.New(), deliverRules(),
		LifecycleMessage{Type: notifications.LifecycleWelcomeNote, OrganizationID: "org-gone"}, deliverNow); !errors.Is(err, database.ErrNoSuchWorkspace) {
		t.Errorf("a workspace that does not exist: %v, want ErrNoSuchWorkspace", err)
	}
}

// 🔴 The production floor is 12:00 UTC on 06-11-2026, the day the note shipped: an owner who joined a minute
// before it never gets the note, one who joined at it does.
func TestWelcomeNoteFloorIsTheDayItShipped(t *testing.T) {
	rules := deliverRules()
	rules.WelcomeNotBefore = WelcomeNoteNotBefore
	now := mustTime("2026-11-06T15:00:00Z")
	for _, tc := range []struct {
		joined   string
		produced bool
	}{
		{"2026-11-06T11:59:00Z", false},
		{"2026-11-06T12:00:00Z", true},
	} {
		s := &deliverStore{first: &database.FirstOwner{UserID: "user-1", JoinedAt: mustTime(tc.joined)}}
		d, err := DeliverLifecycleMessage(context.Background(), s, featurestest.New(), rules,
			LifecycleMessage{Type: notifications.LifecycleWelcomeNote, OrganizationID: "org-1"}, now)
		if err != nil || d.Produced != tc.produced || (!tc.produced && d.Skipped != SkipBeforeFloor) {
			t.Errorf("an owner who joined %s: delivery %+v err %v, want produced = %v", tc.joined, d, err, tc.produced)
		}
	}
}
