//go:build !community

package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/installlook"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// The copy of Iris's document for the install reminders, pinned by its hash in internal/notifications
// (install_look_schema_test.go): every payload produced here is checked against it.
const irisInstallSchemaCopy = "../notifications/testdata/iris/pulse.lifecycle_install_stalled.v1.json"

func irisInstallSchema(t *testing.T) *jsonschema.Resolved {
	t.Helper()
	raw, err := os.ReadFile(irisInstallSchemaCopy)
	if err != nil {
		t.Fatal(err)
	}
	var s jsonschema.Schema
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	rs, err := s.Resolve(&jsonschema.ResolveOptions{BaseURI: "https://iris.invalid/schemas/"})
	if err != nil {
		t.Fatal(err)
	}
	return rs
}

const lookKey = "0123456789abcdef"

// lookRules is deliverRules with day 30 and day 60 configured, and a floor early enough for a site 60 days old.
func lookRules() LifecycleMessageRules {
	r := deliverRules()
	r.InstallStalled.LiveAfterDays, r.InstallStalled.LastAfterDays = 30, 60
	r.InstallStalled.NotBefore = mustTime("2026-08-01T00:00:00Z")
	return r
}

// lookSite is a site from which nothing has arrived, added daysAgo days before deliverNow.
func lookSite(daysAgo int) *database.StalledInstall {
	return &database.StalledInstall{SiteID: "site-1", OrganizationID: "org-1", Domain: "example.com",
		CreatedAt: deliverNow.AddDate(0, 0, -daysAgo).Add(-time.Hour), SiteKey: lookKey}
}

// wordpressLook is a fresh look at example.com: a WordPress homepage on which the test browser found no tag.
func wordpressLook() *installlook.Look {
	browserAt := deliverNow.Add(-30 * time.Minute)
	return &installlook.Look{SiteID: "site-1", Host: "example.com", PageAt: deliverNow.Add(-time.Hour), Page: installlook.PageOpened,
		PageStatus: 200, Platform: "wordpress", PageTag: installlook.TagNone, BrowserAt: &browserAt, Browser: installlook.BrowserMissing}
}

func setupFlowFor(org string) *featurestest.Fake {
	f := featurestest.New()
	f.SetFor(features.SetupFlow, org)
	return f
}

func payloadKeys(p map[string]any) []string {
	var keys []string
	for k := range p {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// The four reminders that print the script carry the site's key and what the look found, for a team with the
// setup-flow beta; the produced payload is one Iris accepts.
//
// MUST FAIL ON: the key or the look missing from any of the four; a payload Iris's document or ValidatePayload refuses;
// the look's instant not the one that decided it.
func TestInstallRemindersCarryWhatTheLookFound(t *testing.T) {
	rs := irisInstallSchema(t)
	for _, c := range []struct {
		typ     notifications.NotificationType
		daysAgo int
	}{
		{notifications.LifecycleInstallStalled, 3},
		{notifications.LifecycleInstallFinal, 14},
		{notifications.LifecycleInstallLive, 30},
		{notifications.LifecycleInstallLast, 60},
	} {
		s := &deliverStore{install: lookSite(c.daysAgo), look: wordpressLook()}
		d := deliver(t, s, setupFlowFor("org-1"), lookRules(), LifecycleMessage{Type: c.typ, SiteID: "site-1"})
		if !d.Produced || len(s.produced) != 1 {
			t.Fatalf("%s: delivery %+v, produced %+v", c.typ, d, s.produced)
		}
		p := s.produced[0].payload
		if p["site_key"] != lookKey {
			t.Errorf("%s: site_key = %v", c.typ, p["site_key"])
		}
		want := map[string]any{"state": "platform", "looked_at": "2026-11-05T11:30:00Z", "platform": "wordpress", "platform_name": "WordPress"}
		if !reflect.DeepEqual(p["site_look"], want) {
			t.Errorf("%s: site_look = %v, want %v", c.typ, p["site_look"], want)
		}
		raw, _ := json.Marshal(p)
		if err := rs.Validate(p); err != nil {
			t.Errorf("%s: the copy of Iris's document refuses %s: %v", c.typ, raw, err)
		}
		if err := notifications.ValidatePayload(c.typ, raw); err != nil {
			t.Errorf("%s: ValidatePayload refuses %s: %v", c.typ, raw, err)
		}
	}
}

// Every way the beta adds nothing, or only the key: a team without it gets exactly today's payload and nothing is read;
// the switch, a failed read, an old look, a look at another address and a look that settled nothing give no finding; a
// filtered site and the day-4 note get neither field.
//
// MUST FAIL ON: a team without the beta given either field, or its look read; a finding while the switch is engaged;
// a failed read failing the send; an old or other-address look said.
func TestInstallRemindersAddNothingTheyCannotStand(t *testing.T) {
	rs := irisInstallSchema(t)
	today := []string{"domain", "site_created_at", "site_id", "traffic"}
	engaged := setupFlowFor("org-1")
	engaged.Set(features.InstallReminderLooksDisabled, true)
	old := wordpressLook()
	old.PageAt, old.BrowserAt = deliverNow.Add(-7*time.Hour), nil
	moved := wordpressLook()
	moved.Host = "example.org"
	unclear := wordpressLook()
	unclear.Browser = installlook.BrowserUnclear
	filtered := lookSite(3)
	filtered.Verified, filtered.Dropped = true, map[string]int64{"quarantined": 4}

	for _, c := range []struct {
		name     string
		typ      notifications.NotificationType
		install  *database.StalledInstall
		look     *installlook.Look
		lookErr  error
		flags    features.Flags
		wantKey  bool
		wantRead bool
	}{
		{"a team without the beta", notifications.LifecycleInstallStalled, lookSite(3), wordpressLook(), nil, setupFlowFor("org-2"), false, false},
		{"another team's beta, day 60", notifications.LifecycleInstallLast, lookSite(60), wordpressLook(), nil, setupFlowFor("org-2"), false, false},
		{"the switch engaged", notifications.LifecycleInstallStalled, lookSite(3), wordpressLook(), nil, engaged, true, false},
		{"the look cannot be read", notifications.LifecycleInstallFinal, lookSite(14), nil, errors.New("database down"), setupFlowFor("org-1"), true, true},
		{"no look", notifications.LifecycleInstallLive, lookSite(30), nil, nil, setupFlowFor("org-1"), true, true},
		{"an old look", notifications.LifecycleInstallStalled, lookSite(3), old, nil, setupFlowFor("org-1"), true, true},
		{"a look at another address", notifications.LifecycleInstallStalled, lookSite(3), moved, nil, setupFlowFor("org-1"), true, true},
		{"a look that settled nothing", notifications.LifecycleInstallStalled, lookSite(3), unclear, nil, setupFlowFor("org-1"), true, true},
		{"a site whose visits were filtered", notifications.LifecycleInstallStalled, filtered, wordpressLook(), nil, setupFlowFor("org-1"), false, false},
		{"the day-4 note", notifications.LifecycleInstallNote, lookSite(7), wordpressLook(), nil, setupFlowFor("org-1"), false, false},
	} {
		s := &deliverStore{install: c.install, look: c.look, lookErr: c.lookErr}
		d, err := DeliverLifecycleMessage(context.Background(), s, c.flags, lookRules(), LifecycleMessage{Type: c.typ, SiteID: "site-1", OrganizationID: "org-1"}, deliverNow)
		if err != nil || !d.Produced || len(s.produced) != 1 {
			t.Fatalf("%s: delivery %+v %v, produced %+v", c.name, d, err, s.produced)
		}
		p := s.produced[0].payload
		if _, has := p["site_look"]; has {
			t.Errorf("%s: carries site_look %v", c.name, p["site_look"])
		}
		if _, has := p["site_key"]; has != c.wantKey {
			t.Errorf("%s: site_key present %v, want %v", c.name, has, c.wantKey)
		}
		if read := len(s.lookAsked) > 0; read != c.wantRead {
			t.Errorf("%s: the look was read %v, want %v", c.name, read, c.wantRead)
		}
		if !c.wantKey && c.typ != notifications.LifecycleInstallNote && c.install.Dropped == nil {
			if keys := payloadKeys(p); !reflect.DeepEqual(keys, today) && !reflect.DeepEqual(keys, append(append([]string(nil), today...), "inactive_deletion_on")) {
				t.Errorf("%s: payload keys %v, want today's %v", c.name, keys, today)
			}
		}
		if err := rs.Validate(p); err != nil {
			raw, _ := json.Marshal(p)
			t.Errorf("%s: the copy of Iris's document refuses %s: %v", c.name, raw, err)
		}
	}
}

// Each state a look can decide travels with the fact its words need, and Iris's document accepts it.
func TestInstallReminderEveryStateTravels(t *testing.T) {
	rs := irisInstallSchema(t)
	at := deliverNow.Add(-time.Hour)
	browserAt := deliverNow.Add(-30 * time.Minute)
	since := deliverNow.Add(-5 * time.Hour)
	base := func(mod func(l *installlook.Look)) *installlook.Look {
		l := &installlook.Look{SiteID: "site-1", Host: "example.com", PageAt: at, Page: installlook.PageOpened, PageStatus: 200,
			PageTag: installlook.TagNone}
		mod(l)
		return l
	}
	browser := func(outcome string) func(l *installlook.Look) {
		return func(l *installlook.Look) { l.BrowserAt, l.Browser = &browserAt, outcome }
	}
	for state, look := range map[string]*installlook.Look{
		installlook.StateNoSuchName:         base(func(l *installlook.Look) { l.Page, l.FailingSince = installlook.PageNoSuchName, &since }),
		installlook.StateNoAnswer:           base(func(l *installlook.Look) { l.Page, l.FailingSince = installlook.PageNoAnswer, &since }),
		installlook.StateErrorStatus:        base(func(l *installlook.Look) { l.PageStatus, l.FailingSince = 503, &since }),
		installlook.StateNotLetIn:           base(func(l *installlook.Look) { l.PageStatus = 403 }),
		installlook.StateRedirectsElsewhere: base(func(l *installlook.Look) { l.FinalHost = "example.org" }),
		installlook.StatePlatform:           base(func(l *installlook.Look) { l.Platform = "nextjs" }),
		installlook.StateScriptOtherDomain: base(func(l *installlook.Look) {
			browser(installlook.BrowserOtherDomain)(l)
			l.BrowserDomain = "example.org"
		}),
		installlook.StateScriptBlockedCSP: base(browser(installlook.BrowserBlockedCSP)),
		installlook.StateScriptWorks:      base(browser(installlook.BrowserWorks)),
		installlook.StateScriptMissing:    base(browser(installlook.BrowserMissing)),
	} {
		s := &deliverStore{install: lookSite(3), look: look}
		deliver(t, s, setupFlowFor("org-1"), lookRules(), LifecycleMessage{Type: notifications.LifecycleInstallStalled, SiteID: "site-1"})
		p := s.produced[0].payload
		l, _ := p["site_look"].(map[string]any)
		if l == nil || l["state"] != state {
			t.Errorf("%s: site_look = %v", state, p["site_look"])
			continue
		}
		if err := rs.Validate(p); err != nil {
			raw, _ := json.Marshal(p)
			t.Errorf("%s: the copy of Iris's document refuses %s: %v", state, raw, err)
		}
	}
}
