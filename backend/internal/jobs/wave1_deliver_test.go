//go:build !community

package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/notifications"
	"github.com/ciphera/pulse-backend/internal/plans"
)

// civil is a calendar day as the lookups return it, UTC midnight (deliverNow is 2026-11-05 12:00 UTC).
func civil(s string) time.Time { return mustTime(s + "T00:00:00Z") }

// mustJSON re-encodes a produced payload, so it can be checked against the type's registered schema.
func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestDeliverPlanEnding(t *testing.T) {
	s := &deliverStore{ending: &database.PlanEnding{OrganizationID: "org-1", EndsOn: civil("2026-11-12"), Reason: database.PlanEndCanceled}}
	d := deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.BillingPlanEnding})
	if !d.Produced || len(s.produced) != 1 {
		t.Fatalf("a cancellation ending in 7 days: delivery %+v produced %+v", d, s.produced)
	}
	e := s.produced[0]
	if e.typ != notifications.BillingPlanEnding || e.dedupKey != "billing_plan_ending:org-1:2026-11-12" || e.link != billingSettingsPath || e.toOwner != "" {
		t.Errorf("event = %+v: the type, one key per workspace and end day, the billing page, the whole workspace", e)
	}
	// * Round 23, D3 A: the free plan as billing counts it travels every time; no older visit, so no hold's day. Its
	// * sites travel too since 10-12-2026, from the plan table (Iris printed its own fallback of 5 until then).
	if e.payload["ends_on"] != "2026-11-12" || e.payload["reason"] != "canceled" || e.payload["free_event_limit"] != float64(10000) ||
		e.payload["free_event_ceiling"] != float64(20000) || e.payload["free_retention_months"] != float64(6) ||
		e.payload["free_site_limit"] != float64(plans.SiteLimit(billing.FreePlanID)) || len(e.payload) != 6 {
		t.Errorf("payload = %v", e.payload)
	}
	if e.payload["free_site_limit"] != float64(5) {
		t.Errorf("free_site_limit = %v, want the free plan's 5 (owner ruling 02-12-2026)", e.payload["free_site_limit"])
	}
	if err := notifications.ValidatePayload(e.typ, mustJSON(t, e.payload)); err != nil {
		t.Errorf("the payload does not match pulse.billing_plan_ending.v1: %v", err)
	}
	if len(s.noticed) != 0 {
		t.Errorf("a cancellation marked a grant notice: %v", s.noticed)
	}

	// * Round 23, D3 A: data older than the free plan's 6 months on the hold's last day goes then, and the email says
	// * when. The hold runs 30 days from the move: a cancellation moves on its end day, a grant the day after its last.
	// * The cutoff is the purge's own (182.5 days before the hold's end).
	for _, tc := range []struct {
		name    string
		ending  database.PlanEnding
		oldest  string // the workspace's oldest counted visit; "" for none
		readErr bool
		hold    string // the hold's day the payload must carry; "" for none
	}{
		{"a cancellation with older data", database.PlanEnding{OrganizationID: "org-1", EndsOn: civil("2026-11-12"), Reason: database.PlanEndCanceled},
			"2026-05-01T10:00:00Z", false, "2026-12-12"},
		{"a grant with older data: the move is the day after", database.PlanEnding{OrganizationID: "org-1", EndsOn: civil("2026-11-10"), Reason: database.PlanEndGrant},
			"2026-05-01T10:00:00Z", false, "2026-12-11"},
		// 2026-12-12 minus 182.5 days is 2026-06-12 12:00 UTC: an hour later is inside the free period on that day.
		{"the oldest visit just inside the free period", database.PlanEnding{OrganizationID: "org-1", EndsOn: civil("2026-11-12"), Reason: database.PlanEndCanceled},
			"2026-06-12T13:00:00Z", false, ""},
		{"the oldest visit just outside it", database.PlanEnding{OrganizationID: "org-1", EndsOn: civil("2026-11-12"), Reason: database.PlanEndCanceled},
			"2026-06-12T11:00:00Z", false, "2026-12-12"},
		{"no counted visit at all", database.PlanEnding{OrganizationID: "org-1", EndsOn: civil("2026-11-12"), Reason: database.PlanEndCanceled},
			"", false, ""},
		{"the read fails: the rule is stated", database.PlanEnding{OrganizationID: "org-1", EndsOn: civil("2026-11-12"), Reason: database.PlanEndCanceled},
			"", true, "2026-12-12"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ending := tc.ending
			s := &deliverStore{ending: &ending}
			if tc.oldest != "" {
				s.oldestVisit, s.hasOldestVisit = mustTime(tc.oldest), true
			}
			if tc.readErr {
				s.oldestErr = errors.New("clickhouse down")
			}
			if d := deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.BillingPlanEnding}); !d.Produced || len(s.produced) != 1 {
				t.Fatalf("delivery %+v produced %+v", d, s.produced)
			}
			p := s.produced[0].payload
			gotHold, _ := p["hold_until"].(string)
			gotOlder, _ := p["older_data"].(bool)
			if gotHold != tc.hold || gotOlder != (tc.hold != "") {
				t.Errorf("hold_until %q older_data %v, want %q and %v (payload %v)", gotHold, gotOlder, tc.hold, tc.hold != "", p)
			}
			if err := notifications.ValidatePayload(notifications.BillingPlanEnding, mustJSON(t, p)); err != nil {
				t.Errorf("the payload does not match pulse.billing_plan_ending.v1: %v", err)
			}
		})
	}

	// * A grant: the email, then the notice that lets the billing pass end it, for that end day only.
	s = &deliverStore{ending: &database.PlanEnding{OrganizationID: "org-1", EndsOn: civil("2026-11-10"), Reason: database.PlanEndGrant}}
	if d := deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.BillingPlanEnding}); !d.Produced ||
		len(s.produced) != 1 || s.produced[0].payload["reason"] != "grant" || s.produced[0].payload["ends_on"] != "2026-11-10" {
		t.Fatalf("a grant ending in 5 days: %+v %+v", d, s.produced)
	}
	if len(s.noticed) != 1 || s.noticed[0] != "org-1 2026-11-10" {
		t.Errorf("notices = %v, want the grant's end day marked once", s.noticed)
	}
	// * A failed mark is an error (the journey asks again; the email is a dedup no-op then), never a silent success.
	s = &deliverStore{noticeErr: errors.New("db down"), ending: &database.PlanEnding{OrganizationID: "org-1", EndsOn: civil("2026-11-10"), Reason: database.PlanEndGrant}}
	if _, err := DeliverLifecycleMessage(context.Background(), s, featurestest.New(), deliverRules(),
		LifecycleMessage{Type: notifications.BillingPlanEnding, OrganizationID: "org-1"}, deliverNow); err == nil {
		t.Error("a failed notice was answered as delivered")
	}

	for _, tc := range []struct {
		name   string
		ending *database.PlanEnding
		flags  func(*featurestest.Fake)
		reason string
	}{
		{"nothing ends", nil, nil, SkipNoLongerTrue},
		{"8 days out", &database.PlanEnding{OrganizationID: "org-1", EndsOn: civil("2026-11-13"), Reason: database.PlanEndCanceled}, nil, SkipTooEarly},
		{"it ended yesterday", &database.PlanEnding{OrganizationID: "org-1", EndsOn: civil("2026-11-04"), Reason: database.PlanEndCanceled}, nil, SkipNoLongerTrue},
		{"a grant 8 days out", &database.PlanEnding{OrganizationID: "org-1", EndsOn: civil("2026-11-13"), Reason: database.PlanEndGrant}, nil, SkipTooEarly},
		{"its switch", &database.PlanEnding{OrganizationID: "org-1", EndsOn: civil("2026-11-10"), Reason: database.PlanEndCanceled},
			func(f *featurestest.Fake) { f.Set(features.PlanEmailsDisabled, true) }, SkipKillSwitch},
		{"the umbrella", &database.PlanEnding{OrganizationID: "org-1", EndsOn: civil("2026-11-10"), Reason: database.PlanEndCanceled},
			func(f *featurestest.Fake) { f.Set(features.CustomerEmailDisabled, true) }, SkipKillSwitch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flags := featurestest.New()
			if tc.flags != nil {
				tc.flags(flags)
			}
			s := &deliverStore{ending: tc.ending}
			wantSkipped(t, deliver(t, s, flags, deliverRules(), LifecycleMessage{Type: notifications.BillingPlanEnding}), s, tc.reason)
		})
	}
	// * The day itself is still "the week before".
	s = &deliverStore{ending: &database.PlanEnding{OrganizationID: "org-1", EndsOn: civil("2026-11-05"), Reason: database.PlanEndCanceled}}
	if d := deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.BillingPlanEnding}); !d.Produced {
		t.Errorf("ending today: %+v", d)
	}
}

func TestDeliverRenewal(t *testing.T) {
	yearly := func(f func(*database.Renewal)) *database.Renewal {
		r := &database.Renewal{OrganizationID: "org-1", RenewsOn: civil("2026-11-19"), PlanID: "business", PageviewLimit: 10000, Interval: "year"}
		if f != nil {
			f(r)
		}
		return r
	}
	s := &deliverStore{renewal: yearly(nil)}
	d := deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.BillingRenewalUpcoming})
	if !d.Produced || len(s.produced) != 1 {
		t.Fatalf("a yearly renewal in 14 days: delivery %+v produced %+v", d, s.produced)
	}
	e := s.produced[0]
	if e.typ != notifications.BillingRenewalUpcoming || e.dedupKey != "billing_renewal_upcoming:org-1:2026-11-19" || e.link != billingSettingsPath {
		t.Errorf("event = %+v", e)
	}
	if e.payload["renews_on"] != "2026-11-19" || e.payload["amount_cents"] != float64(7438) || e.payload["currency"] != "EUR" {
		t.Errorf("payload = %v, want the business price of the yearly price for business at 10,000 (€90.00 with VAT, €74.38 without)", e.payload)
	}
	if err := notifications.ValidatePayload(e.typ, mustJSON(t, e.payload)); err != nil {
		t.Errorf("the payload does not match pulse.billing_renewal_upcoming.v1: %v", err)
	}

	// * A plan the catalog does not know renews on what Mollie charges, which Pulse does not store: no amount.
	s = &deliverStore{renewal: yearly(func(r *database.Renewal) { r.PlanID = "team" })}
	if d := deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.BillingRenewalUpcoming}); !d.Produced {
		t.Fatalf("a legacy plan: %+v", d)
	}
	if p := s.produced[0].payload; len(p) != 1 || p["renews_on"] != "2026-11-19" {
		t.Errorf("a legacy plan's payload = %v, want the date alone", p)
	}
	// * A scheduled yearly change applies at the renewal: its price is the one charged.
	s = &deliverStore{renewal: yearly(func(r *database.Renewal) {
		r.PendingPlanID, r.PendingLimit, r.PendingInterval = "business", 50000, "year"
	})}
	if d := deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.BillingRenewalUpcoming}); !d.Produced || s.produced[0].payload["amount_cents"] != float64(12397) {
		t.Errorf("a scheduled yearly change: %+v %v", d, s.produced)
	}

	for _, tc := range []struct {
		name    string
		renewal *database.Renewal
		reason  string
	}{
		{"nothing renews", nil, SkipNoLongerTrue},
		{"a monthly plan", yearly(func(r *database.Renewal) { r.Interval = "month" }), SkipNoLongerTrue},
		{"15 days out", yearly(func(r *database.Renewal) { r.RenewsOn = civil("2026-11-20") }), SkipTooEarly},
		{"the date has passed", yearly(func(r *database.Renewal) { r.RenewsOn = civil("2026-11-04") }), SkipNoLongerTrue},
		{"a scheduled change to monthly", yearly(func(r *database.Renewal) {
			r.PendingPlanID, r.PendingLimit, r.PendingInterval = "business", 10000, "month"
		}), SkipPlanChanging},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &deliverStore{renewal: tc.renewal}
			wantSkipped(t, deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.BillingRenewalUpcoming}), s, tc.reason)
		})
	}
	flags := featurestest.New()
	flags.Set(features.PlanEmailsDisabled, true)
	s = &deliverStore{renewal: yearly(nil)}
	wantSkipped(t, deliver(t, s, flags, deliverRules(), LifecycleMessage{Type: notifications.BillingRenewalUpcoming}), s, SkipKillSwitch)
}

func TestDeliverInstallStillSilent(t *testing.T) {
	ep := func(site string, startedDaysAgo int, opened time.Time) database.QuietEpisode {
		return database.QuietEpisode{SiteID: site, Domain: site + ".example", StartedAt: deliverNow.AddDate(0, 0, -startedDaysAgo), OpenedAt: opened}
	}
	seen := deliverNow.AddDate(0, 0, -16)
	s := &deliverStore{quiet: []database.QuietEpisode{ep("a", 31, seen), ep("b", 20, seen), ep("c", 45, seen)}}
	d := deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.SiteInstallStillSilent})
	if !d.Produced || len(s.produced) != 2 {
		t.Fatalf("two episodes 30 days old and one 20: delivery %+v produced %+v", d, s.produced)
	}
	for i, site := range []string{"a", "c"} {
		e := s.produced[i]
		started := deliverNow.AddDate(0, 0, -map[string]int{"a": 31, "c": 45}[site])
		if e.typ != notifications.SiteInstallStillSilent || e.siteID != site || e.link != "/sites/"+site ||
			e.dedupKey != siteInstallStillSilentDedupKey(site, started) {
			t.Errorf("event %d = %+v", i, e)
		}
		if e.payload["last_event_at"] != started.Format(time.RFC3339) || e.payload["domain"] != site+".example" || e.payload["site_id"] != site {
			t.Errorf("payload %d = %v: the day-14 email's, the instant of the last event", i, e.payload)
		}
		if err := notifications.ValidatePayload(e.typ, mustJSON(t, e.payload)); err != nil {
			t.Errorf("payload %d does not match pulse.site_install_silent.v1: %v", i, err)
		}
	}
	if k := siteInstallStillSilentDedupKey("a", deliverNow); k != "site_install_still_silent:a:1793880000" {
		t.Errorf("dedup key = %q: the episode's start in Unix seconds, nothing else time-varying", k)
	}

	for _, tc := range []struct {
		name   string
		quiet  []database.QuietEpisode
		rules  func(*LifecycleMessageRules)
		flags  func(*featurestest.Fake)
		reason string
	}{
		{"no open episode", nil, nil, nil, SkipNoLongerTrue},
		{"20 days quiet", []database.QuietEpisode{ep("a", 20, seen)}, nil, nil, SkipTooEarly},
		{"first seen before the floor", []database.QuietEpisode{ep("a", 60, deliverFloor.Add(-time.Hour))}, nil, nil, SkipBeforeFloor},
		{"not configured", []database.QuietEpisode{ep("a", 31, seen)}, func(r *LifecycleMessageRules) { r.InstallStillSilent = nil }, nil, SkipNotConfigured},
		{"the day-14 email's switch", []database.QuietEpisode{ep("a", 31, seen)}, nil,
			func(f *featurestest.Fake) { f.Set(features.InstallSilentNotifyDisabled, true) }, SkipKillSwitch},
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
			s := &deliverStore{quiet: tc.quiet}
			wantSkipped(t, deliver(t, s, flags, rules, LifecycleMessage{Type: notifications.SiteInstallStillSilent}), s, tc.reason)
		})
	}
	// * At the boundary itself: 30 days to the second is on time.
	s = &deliverStore{quiet: []database.QuietEpisode{{SiteID: "a", StartedAt: deliverNow.AddDate(0, 0, -30), OpenedAt: seen}}}
	if d := deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.SiteInstallStillSilent}); !d.Produced {
		t.Errorf("exactly 30 days: %+v", d)
	}
}

func TestDeliverWave1UnknownWorkspace(t *testing.T) {
	for _, typ := range []notifications.NotificationType{notifications.BillingPlanEnding, notifications.BillingRenewalUpcoming, notifications.SiteInstallStillSilent} {
		_, err := DeliverLifecycleMessage(context.Background(), &deliverStore{missing: true}, featurestest.New(), deliverRules(),
			LifecycleMessage{Type: typ, OrganizationID: "org-gone"}, deliverNow)
		if !errors.Is(err, database.ErrNoSuchWorkspace) {
			t.Errorf("%s for a workspace that does not exist: %v, want ErrNoSuchWorkspace", typ, err)
		}
	}
}

// The billing pass's "plan ended" email (W1-c), at the moment the period-end cancellation moves the plan to free:
// the UTC day, one email per workspace and day, a payload the registered schema accepts, and what it says about the data
// (round 23, D3 A): the free plan's numbers always, the hold's day only with older data.
func TestPlanEndedEvent(t *testing.T) {
	free := notifications.PlanEndRetention{FreeEventLimit: 10000, FreeEventCeiling: 20000, FreeRetentionMonths: 6, FreeSiteLimit: 5}
	older := free
	older.OlderData, older.HoldUntil = true, "2026-12-30"
	for _, tc := range []struct {
		name  string
		facts notifications.PlanEndRetention
		want  string
	}{
		{"nothing older", free, `{"ended_on":"2026-11-30","free_event_limit":10000,"free_event_ceiling":20000,"free_retention_months":6,"free_site_limit":5}`},
		{"older data", older, `{"ended_on":"2026-11-30","hold_until":"2026-12-30","older_data":true,"free_event_limit":10000,"free_event_ceiling":20000,"free_retention_months":6,"free_site_limit":5}`},
	} {
		payload, key, err := planEndedEvent("org-1", mustTime("2026-11-30T03:05:00+01:00"), tc.facts)
		if err != nil {
			t.Fatal(err)
		}
		if string(payload) != tc.want || key != "billing_plan_ended:org-1:2026-11-30" {
			t.Errorf("%s: payload %s, key %q", tc.name, payload, key)
		}
		if err := notifications.ValidatePayload(notifications.BillingPlanEnded, payload); err != nil {
			t.Errorf("%s: the payload does not match pulse.billing_plan_ended.v1: %v", tc.name, err)
		}
	}
	if _, key, _ := planEndedEvent("org-1", mustTime("2026-12-01T00:30:00+01:00"), free); key != "billing_plan_ended:org-1:2026-11-30" {
		t.Errorf("00:30 in Brussels on 1 December is still 30 November in UTC: %q", key)
	}
}

func TestDeliverIntegrationStopped(t *testing.T) {
	// * Parked at 23:30 UTC on 4 November: 5 November in Brussels, the site's calendar.
	parked := mustTime("2026-11-04T23:30:00Z")
	gsc := database.StoppedIntegration{SiteID: "site-a", Domain: "a.example", Timezone: "Europe/Brussels",
		Integration: database.IntegrationSearchConsole, KeyRejected: true, StoppedAt: parked}
	bing := database.StoppedIntegration{SiteID: "site-b", Domain: "b.example", Timezone: "",
		Integration: database.IntegrationBing, StoppedAt: parked}
	s := &deliverStore{stopped: []database.StoppedIntegration{gsc, bing}}
	d := deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.SiteIntegrationStopped, Step: 1})
	if !d.Produced || len(s.produced) != 2 {
		t.Fatalf("two stopped connections: delivery %+v produced %+v", d, s.produced)
	}
	e := s.produced[0]
	if e.typ != notifications.SiteIntegrationStopped || e.siteID != "site-a" || e.link != "/sites/site-a/settings?tab=integrations" ||
		e.dedupKey != "site_integration_stopped:site-a:search_console:1793835000:1" {
		t.Errorf("event = %+v", e)
	}
	if e.payload["reason"] != "key_rejected" || e.payload["stopped_on"] != "2026-11-05" || e.payload["step"] != float64(1) ||
		e.payload["integration"] != "search_console" || e.payload["domain"] != "a.example" {
		t.Errorf("payload = %v: a refused credential, the site's own day, step 1", e.payload)
	}
	if e := s.produced[1]; e.payload["reason"] != "unreachable" || e.payload["stopped_on"] != "2026-11-04" {
		t.Errorf("payload = %v: any other failure is unreachable, and a site with no zone counts in UTC", e.payload)
	}
	for _, e := range s.produced {
		if err := notifications.ValidatePayload(e.typ, mustJSON(t, e.payload)); err != nil {
			t.Errorf("the payload does not match pulse.site_integration_stopped.v1: %v", err)
		}
	}

	// * The reminder: only once stopped 3 days, under its own key.
	old := gsc
	old.StoppedAt = deliverNow.AddDate(0, 0, -3)
	s = &deliverStore{stopped: []database.StoppedIntegration{old, gsc}}
	if d := deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.SiteIntegrationStopped, Step: 2}); !d.Produced ||
		len(s.produced) != 1 || s.produced[0].payload["step"] != float64(2) || s.produced[0].dedupKey != siteIntegrationStoppedDedupKey("site-a", "search_console", old.StoppedAt, 2) {
		t.Errorf("step 2: %+v %+v, want only the stop 3 days old", d, s.produced)
	}

	beforeFloor := gsc
	beforeFloor.StoppedAt = deliverFloor.Add(-time.Minute)
	for _, tc := range []struct {
		name    string
		stopped []database.StoppedIntegration
		step    int
		flags   func(*featurestest.Fake)
		reason  string
	}{
		{"nothing is stopped", nil, 1, nil, SkipNoLongerTrue},
		{"stopped before the emails shipped", []database.StoppedIntegration{beforeFloor}, 1, nil, SkipBeforeFloor},
		{"the reminder a day after", []database.StoppedIntegration{gsc}, 2, nil, SkipTooEarly},
		{"its switch", []database.StoppedIntegration{gsc}, 1, func(f *featurestest.Fake) { f.Set(features.IntegrationEmailsDisabled, true) }, SkipKillSwitch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flags := featurestest.New()
			if tc.flags != nil {
				tc.flags(flags)
			}
			s := &deliverStore{stopped: tc.stopped}
			wantSkipped(t, deliver(t, s, flags, deliverRules(), LifecycleMessage{Type: notifications.SiteIntegrationStopped, Step: tc.step}), s, tc.reason)
		})
	}
	if _, err := DeliverLifecycleMessage(context.Background(), &deliverStore{stopped: []database.StoppedIntegration{gsc}}, featurestest.New(),
		deliverRules(), LifecycleMessage{Type: notifications.SiteIntegrationStopped, OrganizationID: "org-1", Step: 3}, deliverNow); !errors.Is(err, ErrLifecycleBadRequest) {
		t.Errorf("step 3: %v, want a bad request", err)
	}
	// * No floor, no email: both integration types are unconfigured without one.
	unfloored := deliverRules()
	unfloored.IntegrationsNotBefore = time.Time{}
	for _, typ := range []notifications.NotificationType{notifications.SiteIntegrationStopped, notifications.SiteIntegrationReady} {
		s := &deliverStore{stopped: []database.StoppedIntegration{gsc}}
		wantSkipped(t, deliver(t, s, featurestest.New(), unfloored, LifecycleMessage{Type: typ, Step: 1}), s, SkipNotConfigured)
	}
}

func TestDeliverIntegrationReady(t *testing.T) {
	connected := deliverNow.AddDate(0, 0, -2)
	bunny := database.ReadyIntegration{SiteID: "site-c", Domain: "c.example", Integration: database.IntegrationBunny,
		ConnectedAt: connected, ReadyAt: connected.Add(time.Hour), From: civil("2025-11-06"), To: civil("2026-11-05")}
	s := &deliverStore{ready: []database.ReadyIntegration{bunny}}
	d := deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.SiteIntegrationReady})
	if !d.Produced || len(s.produced) != 1 {
		t.Fatalf("a first sync two days ago: delivery %+v produced %+v", d, s.produced)
	}
	if !s.readyFrom.Equal(deliverNow.AddDate(0, 0, -7)) {
		t.Errorf("asked for first syncs since %v, want the last 7 days", s.readyFrom)
	}
	e := s.produced[0]
	if e.typ != notifications.SiteIntegrationReady || e.link != "/sites/site-c/cdn" || e.siteID != "site-c" ||
		e.dedupKey != siteIntegrationReadyDedupKey("site-c", "bunny", connected) {
		t.Errorf("event = %+v: bunny.net's data lands on the CDN page", e)
	}
	if e.payload["from"] != "2025-11-06" || e.payload["to"] != "2026-11-05" || e.payload["integration"] != "bunny" {
		t.Errorf("payload = %v", e.payload)
	}
	if err := notifications.ValidatePayload(e.typ, mustJSON(t, e.payload)); err != nil {
		t.Errorf("the payload does not match pulse.site_integration_ready.v1: %v", err)
	}
	gscReady := bunny
	gscReady.Integration, gscReady.SiteID = database.IntegrationSearchConsole, "site-a"
	s = &deliverStore{ready: []database.ReadyIntegration{gscReady}}
	if deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.SiteIntegrationReady}); len(s.produced) != 1 || s.produced[0].link != "/sites/site-a/search" {
		t.Errorf("Search Console's data lands on the Search page: %+v", s.produced)
	}

	old := bunny
	old.ConnectedAt = deliverFloor.Add(-time.Hour)
	empty := bunny
	empty.From, empty.To = time.Time{}, time.Time{}
	for _, tc := range []struct {
		name   string
		ready  []database.ReadyIntegration
		reason string
	}{
		{"nothing became ready", nil, SkipNoLongerTrue},
		{"connected before the emails shipped (a re-sync re-stamps an old connection)", []database.ReadyIntegration{old}, SkipBeforeFloor},
		{"the first sync stored no day", []database.ReadyIntegration{empty}, SkipNoData},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &deliverStore{ready: tc.ready}
			wantSkipped(t, deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.SiteIntegrationReady}), s, tc.reason)
		})
	}
}

func TestDeliverPaymentReminder(t *testing.T) {
	failed := mustTime("2026-10-29T09:15:00Z") // 7 days and 2h45 before deliverNow
	s := &deliverStore{failure: &database.PaymentFailure{OrganizationID: "org-1", FailedAt: failed}}
	d := deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.BillingPaymentReminder})
	if !d.Produced || len(s.produced) != 1 {
		t.Fatalf("a payment failed 7 days ago: delivery %+v produced %+v", d, s.produced)
	}
	e := s.produced[0]
	if e.typ != notifications.BillingPaymentReminder || e.link != billingSettingsPath || e.dedupKey != billingPaymentReminderDedupKey("org-1", failed) {
		t.Errorf("event = %+v", e)
	}
	if e.payload["failed_on"] != "2026-10-29" || e.payload["deadline"] != "2026-11-12" {
		t.Errorf("payload = %v, want failed 29 October, deadline 12 November (14 days)", e.payload)
	}
	if err := notifications.ValidatePayload(e.typ, mustJSON(t, e.payload)); err != nil {
		t.Errorf("the payload does not match pulse.billing_payment_reminder.v1: %v", err)
	}
	for _, tc := range []struct {
		name    string
		failure *database.PaymentFailure
		rules   func(*LifecycleMessageRules)
		flags   func(*featurestest.Fake)
		reason  string
	}{
		{"nothing is unpaid", nil, nil, nil, SkipNoLongerTrue},
		{"day 6", &database.PaymentFailure{OrganizationID: "org-1", FailedAt: deliverNow.AddDate(0, 0, -6)}, nil, nil, SkipTooEarly},
		{"the window has run out", &database.PaymentFailure{OrganizationID: "org-1", FailedAt: deliverNow.AddDate(0, 0, -14)}, nil, nil, SkipNoLongerTrue},
		{"a window no longer than the reminder's day", &database.PaymentFailure{OrganizationID: "org-1", FailedAt: failed},
			func(r *LifecycleMessageRules) { r.DunningDays = 7 }, nil, SkipNotConfigured},
		{"its switch", &database.PaymentFailure{OrganizationID: "org-1", FailedAt: failed}, nil,
			func(f *featurestest.Fake) { f.Set(features.PlanEmailsDisabled, true) }, SkipKillSwitch},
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
			s := &deliverStore{failure: tc.failure}
			wantSkipped(t, deliver(t, s, flags, rules, LifecycleMessage{Type: notifications.BillingPaymentReminder}), s, tc.reason)
		})
	}
	// * Day 10 to the second is on time.
	s = &deliverStore{failure: &database.PaymentFailure{OrganizationID: "org-1", FailedAt: deliverNow.AddDate(0, 0, -10)}}
	if d := deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.BillingPaymentReminder}); !d.Produced {
		t.Errorf("exactly day 10: %+v", d)
	}
}
