//go:build !community

package jobs

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// The offer reminders and the plan-ending email's offer sentence (rulings D19 to D22, copy round 28). The clock is
// offerNow, 10 December 2026 12:00 UTC, after the reminders' floor.
var offerNow = mustTime("2026-12-10T12:00:00Z")

func offerAcceptingIn(days int) *database.BillingOffer {
	d := offerNow.AddDate(0, 0, days)
	return &database.BillingOffer{
		ID: "offer-1", OrganizationID: "org-1", PlanID: "business", EventLimit: 500000, Interval: "year",
		FirstPriceCents: 29000, RenewalPriceCents: 39000, Status: "open",
		AcceptBy:  billingstate.NewChargeDate(d.Year(), d.Month(), d.Day()),
		CreatedAt: mustTime("2026-12-03T00:00:00Z"), // the floor itself: every case below is a day or more after it
	}
}

func deliverOffer(t *testing.T, s *deliverStore, flags features.Flags, step int) (LifecycleDelivery, error) {
	t.Helper()
	return DeliverLifecycleMessage(context.Background(), s, flags, deliverRules(),
		LifecycleMessage{Type: notifications.BillingOfferEnding, OrganizationID: "org-1", Step: step}, offerNow)
}

// TestDeliverOfferEndingStepWindows: step 1 while 2 to 7 days are left, step 2 on the day before and the last day;
// never both at once, nothing once the last day has passed.
//
// MUST FAIL ON: a reminder sent too early, the 7-day email also sent on the day before, an email after the last day.
func TestDeliverOfferEndingStepWindows(t *testing.T) {
	for _, tc := range []struct {
		days, step int
		reason     string // "" = produced
	}{
		{10, 1, SkipTooEarly}, {8, 1, SkipTooEarly}, {7, 1, ""}, {5, 1, ""}, {2, 1, ""},
		{1, 1, SkipSuperseded}, {0, 1, SkipSuperseded}, {-1, 1, SkipNoLongerTrue},
		{10, 2, SkipTooEarly}, {8, 2, SkipTooEarly}, {7, 2, SkipTooEarly}, {5, 2, SkipTooEarly}, {2, 2, SkipTooEarly},
		{1, 2, ""}, {0, 2, ""}, {-1, 2, SkipNoLongerTrue},
	} {
		t.Run(fmt.Sprintf("step %d, %d days left", tc.step, tc.days), func(t *testing.T) {
			s := &deliverStore{offer: offerAcceptingIn(tc.days), managers: []string{"u1"}}
			d, err := deliverOffer(t, s, featurestest.New(), tc.step)
			if err != nil {
				t.Fatal(err)
			}
			if tc.reason != "" {
				wantSkipped(t, d, s, tc.reason)
				return
			}
			if !d.Produced || len(s.produced) != 1 {
				t.Errorf("delivery %+v produced %+v, want produced", d, s.produced)
			}
		})
	}
}

// TestDeliverOfferEndingNamesTheBillingManagers: recipients named one by one, the offer's terms as stored, one key per
// offer and step.
func TestDeliverOfferEndingNamesTheBillingManagers(t *testing.T) {
	offer := offerAcceptingIn(7)
	sites := 12
	offer.SiteLimit = &sites
	s := &deliverStore{offer: offer, managers: []string{"owner-1", "admin-2"}}
	d, err := deliverOffer(t, s, featurestest.New(), 1)
	if err != nil || !d.Produced || len(s.produced) != 1 {
		t.Fatalf("delivery %+v, err %v, produced %+v", d, err, s.produced)
	}
	e := s.produced[0]
	if e.typ != notifications.BillingOfferEnding || e.org != "org-1" || e.dedupKey != "billing_offer_ending:offer-1:1" ||
		e.link != billingSettingsPath || e.label != "view_billing" || fmt.Sprint(e.recipients) != "[owner-1 admin-2]" {
		t.Errorf("event = %+v: the type, one key per offer and step, the billing page, both managers named", e)
	}
	acceptBy := offer.AcceptBy.String()
	want := map[string]any{"plan_id": "business", "event_limit": float64(500000), "site_limit": float64(12), "billing_interval": "year",
		"first_price_cents": float64(29000), "renewal_price_cents": float64(39000), "currency": "EUR", "accept_by": acceptBy}
	if len(e.payload) != len(want) {
		t.Errorf("payload = %v, want %v", e.payload, want)
	}
	for k, v := range want {
		if e.payload[k] != v {
			t.Errorf("payload[%s] = %v, want %v", k, e.payload[k], v)
		}
	}
	if err := notifications.ValidatePayload(e.typ, mustJSON(t, e.payload)); err != nil {
		t.Errorf("the payload does not match pulse.billing_offer.v1: %v", err)
	}

	// Without a site limit of its own the key is absent, and step 2 has its own key.
	s = &deliverStore{offer: offerAcceptingIn(1), managers: []string{"owner-1"}}
	if d, err := deliverOffer(t, s, featurestest.New(), 2); err != nil || !d.Produced || len(s.produced) != 1 ||
		s.produced[0].dedupKey != "billing_offer_ending:offer-1:2" {
		t.Fatalf("step 2: %+v %v %+v", d, err, s.produced)
	}
	if _, has := s.produced[0].payload["site_limit"]; has {
		t.Errorf("site_limit travels without the offer setting one: %v", s.produced[0].payload)
	}
}

// TestDeliverOfferEndingStandsDownForThePlanEndingEmail: ruling D19. A plan ending within the plan-ending window
// supersedes the 7-day reminder (that email names the offer) and leaves the day-before reminder.
func TestDeliverOfferEndingStandsDownForThePlanEndingEmail(t *testing.T) {
	ends := func(days int) *database.PlanEnding {
		d := offerNow.AddDate(0, 0, days)
		return &database.PlanEnding{OrganizationID: "org-1", EndsOn: time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, time.UTC), Reason: database.PlanEndCanceled}
	}
	for _, tc := range []struct {
		name   string
		ending *database.PlanEnding
		step   int
		reason string
	}{
		{"plan ends in 3 days, step 1", ends(3), 1, SkipSuperseded},
		{"plan ends in 7 days, step 1", ends(7), 1, SkipSuperseded},
		{"plan ends today, step 1", ends(0), 1, SkipSuperseded},
		{"plan ends in 8 days, step 1", ends(8), 1, ""},
		{"plan ended yesterday, step 1", ends(-1), 1, ""},
		{"no plan ending, step 1", nil, 1, ""},
		{"plan ends in 3 days, step 2", ends(3), 2, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			days := 5
			if tc.step == 2 {
				days = 1
			}
			s := &deliverStore{offer: offerAcceptingIn(days), managers: []string{"u1"}, ending: tc.ending}
			d, err := deliverOffer(t, s, featurestest.New(), tc.step)
			if err != nil {
				t.Fatal(err)
			}
			if tc.reason != "" {
				wantSkipped(t, d, s, tc.reason)
			} else if !d.Produced {
				t.Errorf("delivery %+v, want produced", d)
			}
		})
	}
}

func TestDeliverOfferEndingSkipsAndRefuses(t *testing.T) {
	old := offerAcceptingIn(5)
	old.CreatedAt = mustTime("2026-12-02T23:59:59Z")
	onFloor := offerAcceptingIn(5)
	onFloor.CreatedAt = offerEmailsNotBefore
	for _, tc := range []struct {
		name     string
		offer    *database.BillingOffer
		managers []string
		flags    func(*featurestest.Fake)
		reason   string // "" = produced
	}{
		{"no open offer (accepted, withdrawn, none)", nil, []string{"u1"}, nil, SkipNoLongerTrue},
		{"an offer created before the floor", old, []string{"u1"}, nil, SkipBeforeFloor},
		{"an offer created at the floor", onFloor, []string{"u1"}, nil, ""},
		{"nobody manages billing", offerAcceptingIn(5), nil, nil, SkipNoRecipients},
		{"its switch", offerAcceptingIn(5), []string{"u1"}, func(f *featurestest.Fake) { f.Set(features.PlanEmailsDisabled, true) }, SkipKillSwitch},
		{"the umbrella", offerAcceptingIn(5), []string{"u1"}, func(f *featurestest.Fake) { f.Set(features.CustomerEmailDisabled, true) }, SkipKillSwitch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flags := featurestest.New()
			if tc.flags != nil {
				tc.flags(flags)
			}
			s := &deliverStore{offer: tc.offer, managers: tc.managers}
			d, err := deliverOffer(t, s, flags, 1)
			if err != nil {
				t.Fatal(err)
			}
			if tc.reason == "" {
				if !d.Produced {
					t.Errorf("delivery %+v, want produced", d)
				}
				return
			}
			wantSkipped(t, d, s, tc.reason)
		})
	}
	for _, step := range []int{0, 3} {
		if _, err := deliverOffer(t, &deliverStore{offer: offerAcceptingIn(5), managers: []string{"u1"}}, featurestest.New(), step); !errors.Is(err, ErrLifecycleBadRequest) {
			t.Errorf("step %d: %v, want a bad request", step, err)
		}
	}
	if _, err := deliverOffer(t, &deliverStore{offerErr: errors.New("db down")}, featurestest.New(), 1); err == nil {
		t.Error("a failed offer read must fail the message (Dittofeed ends the journey on an HTTP failure only when nothing true can fail; this is an error)")
	}
	if _, err := deliverOffer(t, &deliverStore{offer: offerAcceptingIn(5), managersErr: errors.New("db down")}, featurestest.New(), 1); err == nil {
		t.Error("a failed audience read must be an error, never an empty audience")
	}
}

// TestPlanEndingEmailNamesTheOpenOffer: ruling D19. An open, unexpired offer travels in the plan-ending payload; none,
// an expired one or a failed read leaves the payload as it was.
func TestPlanEndingEmailNamesTheOpenOffer(t *testing.T) {
	ending := &database.PlanEnding{OrganizationID: "org-1", EndsOn: civil("2026-12-13"), Reason: database.PlanEndCanceled}
	run := func(s *deliverStore) map[string]any {
		t.Helper()
		s.ending = ending
		d, err := DeliverLifecycleMessage(context.Background(), s, featurestest.New(), deliverRules(),
			LifecycleMessage{Type: notifications.BillingPlanEnding, OrganizationID: "org-1"}, offerNow)
		if err != nil || !d.Produced || len(s.produced) != 1 {
			t.Fatalf("delivery %+v, err %v, produced %+v", d, err, s.produced)
		}
		p := s.produced[0].payload
		if err := notifications.ValidatePayload(notifications.BillingPlanEnding, mustJSON(t, p)); err != nil {
			t.Errorf("the payload does not match pulse.billing_plan_ending.v1: %v", err)
		}
		return p
	}

	open := offerAcceptingIn(4)
	p := run(&deliverStore{offer: open})
	if p["offer_accept_by"] != open.AcceptBy.String() || p["offer_plan_id"] != "business" {
		t.Errorf("an open offer: payload = %v, want its last day and plan named", p)
	}
	// The offer's last day itself is still open.
	if p := run(&deliverStore{offer: offerAcceptingIn(0)}); p["offer_accept_by"] == nil {
		t.Errorf("an offer on its last day: payload = %v, want it named", p)
	}
	for name, s := range map[string]*deliverStore{
		"no offer":        {},
		"an expired one":  {offer: offerAcceptingIn(-1)},
		"a failed read":   {offerErr: errors.New("db down")},
		"a withdrawn one": {offer: nil},
	} {
		p := run(s)
		if _, has := p["offer_accept_by"]; has {
			t.Errorf("%s: payload = %v, want no offer sentence", name, p)
		}
		if _, has := p["offer_plan_id"]; has {
			t.Errorf("%s: payload = %v, want no offer plan", name, p)
		}
		if len(p) != 6 {
			t.Errorf("%s: payload = %v, want the six keys it always has (the free plan's sites since 10-12-2026)", name, p)
		}
	}
}

// TestOfferFeedTraits: the offer journey's facts. offer_open only for an open, unexpired offer, and the two instants
// at 08:00 UTC 7 days and 1 day before its last day.
func TestOfferFeedTraits(t *testing.T) {
	now := *tptr("2026-12-05T22:00:00Z")
	got := segmentFactTraits(&database.SegmentFacts{OpenOfferAcceptBy: tptr("2026-12-20T00:00:00Z")}, nil, false, now)
	if got["offer_open"] != true || got["offer_notice_1_at"] != "2026-12-13T08:00:00Z" || got["offer_notice_2_at"] != "2026-12-19T08:00:00Z" {
		t.Errorf("an offer open until 20 December: %v %v %v", got["offer_open"], got["offer_notice_1_at"], got["offer_notice_2_at"])
	}
	// Across a month boundary.
	got = segmentFactTraits(&database.SegmentFacts{OpenOfferAcceptBy: tptr("2027-01-03T00:00:00Z")}, nil, false, now)
	if got["offer_notice_1_at"] != "2026-12-27T08:00:00Z" || got["offer_notice_2_at"] != "2027-01-02T08:00:00Z" {
		t.Errorf("an offer open until 3 January: %v %v", got["offer_notice_1_at"], got["offer_notice_2_at"])
	}
	got = segmentFactTraits(&database.SegmentFacts{}, nil, false, now)
	if got["offer_open"] != false || got["offer_notice_1_at"] != nil || got["offer_notice_2_at"] != nil {
		t.Errorf("no open offer: %v %v %v, want false and two nulls", got["offer_open"], got["offer_notice_1_at"], got["offer_notice_2_at"])
	}
}

// TestOfferEmailRouting: the made email is a wave 3 moment (Dittofeed's message path, no switch of its own); the
// reminder is a lifecycle type under the plan emails' switch, and no routed type.
func TestOfferEmailRouting(t *testing.T) {
	if messageWaves[notifications.BillingOfferMade] != 3 {
		t.Errorf("BillingOfferMade is in wave %d, want 3", messageWaves[notifications.BillingOfferMade])
	}
	if _, routed := messageWaves[notifications.BillingOfferEnding]; routed {
		t.Error("BillingOfferEnding is a lifecycle message, not a routed type")
	}
	if sw, ok := lifecycleSwitchFor(notifications.BillingOfferEnding); !ok || sw != features.PlanEmailsDisabled {
		t.Errorf("BillingOfferEnding's switch = %q, %v, want %s", sw, ok, features.PlanEmailsDisabled)
	}
	if _, ok := lifecycleSwitchFor(notifications.BillingOfferMade); ok {
		t.Error("BillingOfferMade has no lifecycle switch: it is produced by the operator's route")
	}
	r := DittofeedRouting{Flags: featurestest.New()}
	if !r.HasWave(notifications.BillingOfferMade) {
		t.Error("HasWave: the offer email moves, so the chokepoint counts it")
	}
}

// TestDeliverOfferEndingStandsDownRightAfterTheOfferWasMade: a reminder whose moment (08:00 UTC, 7 days or 1 day before
// the last day) comes less than a day after the offer was made, or before it, is superseded by the email sent when the
// offer was made (ruling D19); a day or more after it, the reminder goes.
//
// MUST FAIL ON: a 7-day reminder minutes after the made email for an offer made inside its window.
func TestDeliverOfferEndingStandsDownRightAfterTheOfferWasMade(t *testing.T) {
	for _, tc := range []struct {
		name      string
		days      int // the last day, counted from offerNow (10 Dec 12:00 UTC)
		step      int
		createdAt string // when the offer was made
		reason    string // "" = produced
	}{
		// last day 15 Dec: step 1's moment is 8 Dec 08:00
		{"step 1, made after its moment", 5, 1, "2026-12-09T10:00:00Z", SkipSuperseded},
		{"step 1, made 23 hours before its moment", 5, 1, "2026-12-07T09:00:00Z", SkipSuperseded},
		{"step 1, made 25 hours before its moment", 5, 1, "2026-12-07T07:00:00Z", ""},
		// last day 11 Dec: step 2's moment is 10 Dec 08:00
		{"step 2, made after its moment", 1, 2, "2026-12-10T11:00:00Z", SkipSuperseded},
		{"step 2, made 23 hours before its moment", 1, 2, "2026-12-09T09:00:00Z", SkipSuperseded},
		{"step 2, made 25 hours before its moment", 1, 2, "2026-12-09T07:00:00Z", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			offer := offerAcceptingIn(tc.days)
			offer.CreatedAt = mustTime(tc.createdAt)
			s := &deliverStore{offer: offer, managers: []string{"u1"}}
			d, err := deliverOffer(t, s, featurestest.New(), tc.step)
			if err != nil {
				t.Fatal(err)
			}
			if tc.reason != "" {
				wantSkipped(t, d, s, tc.reason)
				return
			}
			if !d.Produced || len(s.produced) != 1 {
				t.Errorf("delivery %+v produced %+v, want produced", d, s.produced)
			}
		})
	}
}
