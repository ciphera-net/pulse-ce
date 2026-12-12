package api

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// The "a member joined" email (copy round 18) against a fake store (fakeShareLinkStore: the same two calls): who is told,
// what they are told, and never the person who joined or the whole team.

// MUST FAIL ON: a member told, the person who joined told (an admin link makes them an admin before the list is read),
// the team fan-out, a payload that drops the role or the day, a day that is not UTC's, a key shared between two joins.
func TestAnnounceMemberJoinedTellsTheOtherOwnersAndAdmins(t *testing.T) {
	const org = "11111111-1111-4111-8111-111111111111"
	const joiner = "44444444-4444-4444-8444-444444444444"
	store := &fakeShareLinkStore{members: []database.OrgMember{
		{UserID: "owner-1", RoleSlug: "owner"}, {UserID: "admin-1", RoleSlug: "admin"}, {UserID: "member-1", RoleSlug: "member"},
		{UserID: "broken-1", RoleSlug: ""}, {UserID: joiner, RoleSlug: "admin"}, {UserID: "admin-2", RoleSlug: "admin"},
	}}
	// 25 November 00:30 in Brussels is still 24 November in UTC: the day is UTC's, as the role change's is.
	now := time.Date(2026, 11, 25, 0, 30, 0, 0, time.FixedZone("CET", 3600))
	announceMemberJoined(context.Background(), store, org, joiner, "admin", now)

	if len(store.events) != 1 {
		t.Fatalf("events = %+v, want one", store.events)
	}
	e := store.events[0]
	want := []messaging.Subject{{SubjectType: "ciphera_user", SubjectRef: "owner-1"}, {SubjectType: "ciphera_user", SubjectRef: "admin-1"},
		{SubjectType: "ciphera_user", SubjectRef: "admin-2"}}
	if !reflect.DeepEqual(e.opts.Recipients, want) {
		t.Errorf("recipients = %+v, want the owner and the two other admins, never a member or the person who joined", e.opts.Recipients)
	}
	wantPayload := map[string]any{"user_id": joiner, "role": "admin", "joined_on": "2026-11-24"}
	if e.typ != notifications.TeamMemberJoinedViaLink || e.orgID != org || !reflect.DeepEqual(e.payload, wantPayload) {
		t.Errorf("event = %+v, want team_member_joined_via_link %v", e, wantPayload)
	}
	if e.link != "/settings/organization/members" || e.label != "view_team" || e.opts.SiteID != nil ||
		!strings.HasPrefix(e.opts.DedupKey, "team_member_joined_via_link:"+org+":"+joiner+":") {
		t.Errorf("link %q, label %q, site %v, key %q: want the team page, no site, a key per join", e.link, e.label, e.opts.SiteID, e.opts.DedupKey)
	}

	// Leaving and joining again is another join: another key.
	announceMemberJoined(context.Background(), store, org, joiner, "admin", now.Add(time.Minute))
	if len(store.events) != 2 || store.events[1].opts.DedupKey == e.opts.DedupKey {
		t.Errorf("a second join: %d events, keys %q and %q, want two events with two keys", len(store.events), e.opts.DedupKey,
			store.events[len(store.events)-1].opts.DedupKey)
	}
}

// TestAnnounceMemberJoinedNeverFansOut: an empty recipient list is the team fan-out at the chokepoint, so a team whose
// only owner or admin is the person who joined, a team of members, or a failed member read tells nobody.
func TestAnnounceMemberJoinedNeverFansOut(t *testing.T) {
	const org = "11111111-1111-4111-8111-111111111111"
	const joiner = "44444444-4444-4444-8444-444444444444"
	now := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
	for name, store := range map[string]*fakeShareLinkStore{
		"members only":         {members: []database.OrgMember{{UserID: "member-1", RoleSlug: "member"}, {UserID: joiner, RoleSlug: "member"}}},
		"the joiner the admin": {members: []database.OrgMember{{UserID: joiner, RoleSlug: "admin"}, {UserID: "member-1", RoleSlug: "member"}}},
		"nobody":               {},
		"the read failed":      {listErr: errors.New("db down"), members: []database.OrgMember{{UserID: "owner-1", RoleSlug: "owner"}}},
	} {
		announceMemberJoined(context.Background(), store, org, joiner, "member", now)
		if len(store.events) != 0 {
			t.Errorf("%s: produced %+v, want nothing", name, store.events)
		}
	}
}
