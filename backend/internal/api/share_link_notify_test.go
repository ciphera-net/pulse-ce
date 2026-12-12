package api

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// The dashboard shared by link (copy round 9, N6) against a fake store: who is told, what they are told, and never the
// whole team.

type fakeShareLinkStore struct {
	members []database.OrgMember
	listErr error
	events  []fakeProducedEvent
}

func (f *fakeShareLinkStore) ListOrgMembers(context.Context, string) ([]database.OrgMember, error) {
	return f.members, f.listErr
}

func (f *fakeShareLinkStore) CreateAndFanoutEvent(_ context.Context, orgID string, typ notifications.NotificationType, payload json.RawMessage,
	linkURL *string, linkLabelKey *string, opts messaging.ProduceOpts) (string, int, error) {
	if err := notifications.ValidatePayload(typ, payload); err != nil {
		return "", 0, err
	}
	var p map[string]any
	_ = json.Unmarshal(payload, &p)
	e := fakeProducedEvent{orgID: orgID, typ: typ, payload: p, opts: opts}
	if linkURL != nil {
		e.link = *linkURL
	}
	if linkLabelKey != nil {
		e.label = *linkLabelKey
	}
	f.events = append(f.events, e)
	return "event", len(opts.Recipients), nil
}

func TestShareLinkSwitchedOn(t *testing.T) {
	for _, tc := range []struct{ before, after, want bool }{
		{false, true, true}, {true, true, false}, {true, false, false}, {false, false, false},
	} {
		if got := shareLinkSwitchedOn(tc.before, tc.after); got != tc.want {
			t.Errorf("shareLinkSwitchedOn(%v, %v) = %v, want %v", tc.before, tc.after, got, tc.want)
		}
	}
}

func TestAnnounceShareLinkEnabledTellsTheOwnerAndAdminsOnly(t *testing.T) {
	org := "11111111-1111-4111-8111-111111111111"
	site := &database.Site{ID: "22222222-2222-4222-8222-222222222222", OrganizationID: &org, Domain: "example.com", Timezone: "Pacific/Auckland"}
	store := &fakeShareLinkStore{members: []database.OrgMember{
		{UserID: "owner-1", RoleSlug: "owner"}, {UserID: "admin-1", RoleSlug: "admin"}, {UserID: "member-1", RoleSlug: "member"},
		{UserID: "broken-1", RoleSlug: ""}, {UserID: "admin-2", RoleSlug: "admin"},
	}}
	// 6 November 12:00 UTC is already 7 November 01:00 in Auckland: the day is the site's.
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	announceShareLinkEnabled(context.Background(), store, site, now)

	if len(store.events) != 1 {
		t.Fatalf("events = %+v, want one", store.events)
	}
	e := store.events[0]
	want := []messaging.Subject{{SubjectType: "ciphera_user", SubjectRef: "owner-1"}, {SubjectType: "ciphera_user", SubjectRef: "admin-1"},
		{SubjectType: "ciphera_user", SubjectRef: "admin-2"}}
	if !reflect.DeepEqual(e.opts.Recipients, want) {
		t.Errorf("recipients = %+v, want the owner and both admins, never a member", e.opts.Recipients)
	}
	if wantPayload := map[string]any{"site_id": site.ID, "domain": "example.com", "enabled_on": "2026-11-07"}; e.typ != notifications.SiteShareLinkEnabled ||
		e.orgID != org || !reflect.DeepEqual(e.payload, wantPayload) {
		t.Errorf("event = %+v, want site_share_link_enabled %v", e, wantPayload)
	}
	if e.link != "/sites/"+site.ID+"/settings?tab=visibility" || e.opts.SiteID == nil || *e.opts.SiteID != site.ID ||
		!strings.HasPrefix(e.opts.DedupKey, "site_share_link_enabled:"+site.ID+":") {
		t.Errorf("link %q, site %v, key %q: want the sharing tab, the site, a key per switch", e.link, e.opts.SiteID, e.opts.DedupKey)
	}
}

// TestAnnounceShareLinkEnabledNeverFansOut: an empty recipient list is the team fan-out at the chokepoint, so a team
// with no owner or admin, a failed member read or a site with no workspace tells nobody.
func TestAnnounceShareLinkEnabledNeverFansOut(t *testing.T) {
	org := "11111111-1111-4111-8111-111111111111"
	site := &database.Site{ID: "22222222-2222-4222-8222-222222222222", OrganizationID: &org, Domain: "example.com"}
	now := time.Date(2026, 11, 7, 10, 0, 0, 0, time.UTC)
	for name, store := range map[string]*fakeShareLinkStore{
		"members only":    {members: []database.OrgMember{{UserID: "member-1", RoleSlug: "member"}}},
		"nobody":          {},
		"the read failed": {listErr: errors.New("db down"), members: []database.OrgMember{{UserID: "owner-1", RoleSlug: "owner"}}},
	} {
		announceShareLinkEnabled(context.Background(), store, site, now)
		if len(store.events) != 0 {
			t.Errorf("%s: produced %+v, want nothing", name, store.events)
		}
	}
	store := &fakeShareLinkStore{members: []database.OrgMember{{UserID: "owner-1", RoleSlug: "owner"}}}
	announceShareLinkEnabled(context.Background(), store, &database.Site{ID: site.ID, Domain: "example.com"}, now)
	if len(store.events) != 0 {
		t.Errorf("a site with no workspace produced %+v", store.events)
	}
}
