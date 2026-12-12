//go:build !community

package jobs

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// The monitor still down a day after its down email (copy round 8, N3): produced only while the outage the down
// email's key names is still open, a day on, in the asking workspace.
//
// MUST FAIL ON: the reminder for a different (newer) outage, for another workspace's monitor, before the 24 hours,
// without the slack at the boundary, with a payload or key that is not the outage's, or under its kill switch.
func TestDeliverMonitorStillDown(t *testing.T) {
	const monitor, site = "mon-1", "site-1"
	started := deliverNow.Add(-25 * time.Hour).Truncate(time.Second).Add(400 * time.Millisecond) // sub-second, as Postgres stores it
	downKey := fmt.Sprintf("uptime_down:%s:%d", monitor, started.Unix())
	open := func(start time.Time, org string) *database.OpenUptimeIncident {
		return &database.OpenUptimeIncident{MonitorID: monitor, SiteID: site, Domain: "example.com", OrganizationID: org, StartedAt: start}
	}
	msg := LifecycleMessage{Type: notifications.UptimeMonitorStillDown, OrganizationID: "org-1", MessageID: downKey}

	s := &deliverStore{incident: open(started, "org-1")}
	d := deliver(t, s, featurestest.New(), deliverRules(), msg)
	if !d.Produced || len(s.produced) != 1 {
		t.Fatalf("an outage open for 25 hours: delivery %+v produced %+v", d, s.produced)
	}
	e := s.produced[0]
	if e.org != "org-1" || e.typ != notifications.UptimeMonitorStillDown || e.siteID != site ||
		e.link != "/sites/site-1/uptime" || e.label != "view_uptime" ||
		e.dedupKey != fmt.Sprintf("uptime_still_down:%s:%d", monitor, started.Unix()) {
		t.Errorf("event = %+v", e)
	}
	if e.payload["monitor_id"] != monitor || e.payload["site_id"] != site || e.payload["domain"] != "example.com" ||
		e.payload["down_since"] != started.UTC().Format(time.RFC3339Nano) {
		t.Errorf("payload = %v", e.payload)
	}
	if err := notifications.ValidatePayload(e.typ, mustJSON(t, e.payload)); err != nil {
		t.Errorf("the payload does not match pulse.uptime_monitor_still_down.v1: %v", err)
	}
	if len(s.asked) != 1 || s.asked[0] != monitor {
		t.Errorf("asked for monitors %v, want the key's %s", s.asked, monitor)
	}

	for _, tc := range []struct {
		name     string
		incident *database.OpenUptimeIncident
		key      string
		flags    func(*featurestest.Fake)
		reason   string
	}{
		{"recovered (no open outage)", nil, downKey, nil, SkipNoLongerTrue},
		{"a newer outage, not the one the key names", open(started.Add(2*time.Hour), "org-1"), downKey, nil, SkipNoLongerTrue},
		{"another workspace's monitor", open(started, "org-2"), downKey, nil, SkipNoLongerTrue},
		{"23 hours in", open(deliverNow.Add(-23*time.Hour), "org-1"),
			fmt.Sprintf("uptime_down:%s:%d", monitor, deliverNow.Add(-23*time.Hour).Unix()), nil, SkipTooEarly},
		{"its switch", open(started, "org-1"), downKey,
			func(f *featurestest.Fake) { f.Set(features.MonitorStillDownDisabled, true) }, SkipKillSwitch},
		{"the umbrella", open(started, "org-1"), downKey,
			func(f *featurestest.Fake) { f.Set(features.CustomerEmailDisabled, true) }, SkipKillSwitch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flags := featurestest.New()
			if tc.flags != nil {
				tc.flags(flags)
			}
			s := &deliverStore{incident: tc.incident}
			m := msg
			m.MessageID = tc.key
			wantSkipped(t, deliver(t, s, flags, deliverRules(), m), s, tc.reason)
		})
	}

	// * The check's email choice (phase 7): off skips the reminder; the admins, or the member "Only me" names while on
	// * the team (the admins once not), get it by name; the whole team is Iris's fan-out (no names).
	me := "user-me"
	for _, tc := range []struct {
		name   string
		notice database.UptimeNoticeSite
		want   []string
		skip   string
	}{
		{"off", database.UptimeNoticeSite{OrganizationID: "org-1", AlertEmail: "off"}, nil, SkipEmailsOff},
		{"the admins", database.UptimeNoticeSite{OrganizationID: "org-1", AlertEmail: "admins"}, []string{"admin-1", "admin-2"}, ""},
		{"only me, on the team", database.UptimeNoticeSite{OrganizationID: "org-1", AlertEmail: "me", AlertEmailUser: &me}, []string{me}, ""},
		{"only me, gone from the team", database.UptimeNoticeSite{OrganizationID: "org-1", AlertEmail: "me", AlertEmailUser: &me}, []string{"admin-1", "admin-2"}, ""},
		{"the team", database.UptimeNoticeSite{OrganizationID: "org-1", AlertEmail: "team"}, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			notice := tc.notice
			s := &deliverStore{incident: open(started, "org-1"), uptimeNotice: &notice, admins: []string{"admin-1", "admin-2"},
				members: map[string]bool{me: tc.name == "only me, on the team"}}
			d := deliver(t, s, featurestest.New(), deliverRules(), msg)
			if tc.skip != "" {
				wantSkipped(t, d, s, tc.skip)
				return
			}
			if !d.Produced || len(s.produced) != 1 {
				t.Fatalf("delivery %+v produced %+v", d, s.produced)
			}
			if got := s.produced[0].recipients; fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Errorf("recipients %v, want %v", got, tc.want)
			}
		})
	}

	// * A journey that wakes at the boundary, a little early on its own clock, is on time.
	edge := deliverNow.Add(-monitorStillDownAfter + 30*time.Second)
	s = &deliverStore{incident: open(edge, "org-1")}
	m := msg
	m.MessageID = fmt.Sprintf("uptime_down:%s:%d", monitor, edge.Unix())
	if d := deliver(t, s, featurestest.New(), deliverRules(), m); !d.Produced {
		t.Errorf("30 s short of 24 hours (inside the slack): %+v, want produced", d)
	}
}

// A still-down message must name its outage, and only it may carry a key among the lifecycle types.
func TestStillDownMessageIDRules(t *testing.T) {
	for name, m := range map[string]LifecycleMessage{
		"still down without a key":   {Type: notifications.UptimeMonitorStillDown, OrganizationID: "org-1"},
		"still down, not a down key": {Type: notifications.UptimeMonitorStillDown, OrganizationID: "org-1", MessageID: "uptime_recovered:mon-1:1762300000"},
		"still down, no start":       {Type: notifications.UptimeMonitorStillDown, OrganizationID: "org-1", MessageID: "uptime_down:mon-1:"},
		"a renewal with a key":       {Type: notifications.BillingRenewalUpcoming, OrganizationID: "org-1", MessageID: "uptime_down:mon-1:1762300000"},
	} {
		_, err := DeliverLifecycleMessage(t.Context(), &deliverStore{}, featurestest.New(), deliverRules(), m, deliverNow)
		if !errors.Is(err, ErrLifecycleBadRequest) {
			t.Errorf("%s: err = %v, want ErrLifecycleBadRequest", name, err)
		}
	}
}

func TestParseUptimeDownKey(t *testing.T) {
	if id, at, ok := parseUptimeDownKey("uptime_down:7f1c2c9e-0000-4000-8000-000000000001:1762300000"); !ok ||
		id != "7f1c2c9e-0000-4000-8000-000000000001" || at != 1762300000 {
		t.Errorf("a down key: %q %d %v", id, at, ok)
	}
	for _, bad := range []string{"", "uptime_down", "uptime_down::1762300000", "uptime_down:m:abc", "uptime_down:m:-5", "uptime_ssl:m:1762300000", "uptime_down:m:1:2"} {
		if _, _, ok := parseUptimeDownKey(bad); ok {
			t.Errorf("%q parsed as a down key", bad)
		}
	}
}
