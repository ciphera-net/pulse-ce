//go:build !community

package jobs

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/VictorAvelar/mollie-api-go/v4/mollie"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// cardReadCounts is pulse_billing_card_expiry_reads_total by outcome, read before and after a pass.
func cardReadCounts() map[string]float64 {
	out := map[string]float64{}
	for _, o := range metrics.BillingCardExpiryReadOutcomes {
		out[o] = testutil.ToFloat64(metrics.BillingCardExpiryReads.WithLabelValues(o))
	}
	return out
}

// The card that expires before the next charge (copy round 8 N4): the billing pass's read of the mandate, the
// lifecycle path's two steps, and the facts the feed gives Dittofeed's journey.

type cardRead struct {
	expires *time.Time
	err     error
}

// fakeCardStore is organization_billing as the card read sees it: the due list, and every write.
type fakeCardStore struct {
	due      []database.CardExpiryCheck
	listErr  error
	before   time.Time
	limit    int
	replaced map[string]bool // org → the mandate changed during the read: the write matches no row
	writeErr map[string]error
	recorded []string // "org mandate day checkedAt", day "-" for no card
}

func (s *fakeCardStore) ListCardExpiryChecksDue(_ context.Context, checkedBefore time.Time, limit int) ([]database.CardExpiryCheck, error) {
	s.before, s.limit = checkedBefore, limit
	return s.due, s.listErr
}

func (s *fakeCardStore) RecordCardExpiry(_ context.Context, orgID, mandateID string, expiresOn *time.Time, checkedAt time.Time) (bool, error) {
	if err := s.writeErr[orgID]; err != nil {
		return false, err
	}
	if s.replaced[orgID] {
		return false, nil
	}
	day := "-"
	if expiresOn != nil {
		day = expiresOn.Format(time.DateOnly)
	}
	s.recorded = append(s.recorded, fmt.Sprintf("%s %s %s %s", orgID, mandateID, day, checkedAt.Format(time.RFC3339)))
	return true, nil
}

// fakeMandates is Mollie's mandates, by "customer/mandate".
type fakeMandates struct {
	reads map[string]cardRead
	asked []string
	stop  func() // called after the first read (cancels the pass's context)
	took  func() // called on each read (advances a test's clock)
}

func (m *fakeMandates) GetMandateCardExpiry(_ context.Context, customerID, mandateID string) (*time.Time, error) {
	key := customerID + "/" + mandateID
	m.asked = append(m.asked, key)
	if m.stop != nil {
		m.stop()
	}
	if m.took != nil {
		m.took()
	}
	r, ok := m.reads[key]
	if !ok {
		return nil, fmt.Errorf("unexpected read %s", key)
	}
	return r.expires, r.err
}

func TestRefreshCardExpiriesStoresWhatEachReadFound(t *testing.T) {
	now := mustTime("2026-11-07T09:00:00Z")
	nov := civil("2026-11-30")
	notFound := fmt.Errorf("mollie get mandate: %w", &mollie.BaseError{Status: 404, Title: "Not Found"})
	store := &fakeCardStore{
		due: []database.CardExpiryCheck{
			{OrganizationID: "org-card", CustomerID: "cst_1", MandateID: "mdt_1"},
			{OrganizationID: "org-sepa", CustomerID: "cst_2", MandateID: "mdt_2"},
			{OrganizationID: "org-gone", CustomerID: "cst_3", MandateID: "mdt_3"},
			{OrganizationID: "org-down", CustomerID: "cst_4", MandateID: "mdt_4"},
			{OrganizationID: "org-new", CustomerID: "cst_5", MandateID: "mdt_5"},
			{OrganizationID: "org-dberr", CustomerID: "cst_6", MandateID: "mdt_6"},
			{OrganizationID: "org-refused", CustomerID: "cst_7", MandateID: "mdt_7"},
			{OrganizationID: "org-throttled", CustomerID: "cst_8", MandateID: "mdt_8"},
		},
		replaced: map[string]bool{"org-new": true},
		writeErr: map[string]error{"org-dberr": errors.New("db down")},
	}
	mollieReads := &fakeMandates{reads: map[string]cardRead{
		"cst_1/mdt_1": {expires: &nov},
		"cst_2/mdt_2": {},
		"cst_3/mdt_3": {err: notFound},
		"cst_4/mdt_4": {err: errors.New("mollie get mandate: 503")},
		"cst_5/mdt_5": {expires: &nov},
		"cst_6/mdt_6": {expires: &nov},
		"cst_7/mdt_7": {err: fmt.Errorf("mollie get mandate: %w", &mollie.BaseError{Status: 403, Title: "Forbidden"})},
		"cst_8/mdt_8": {err: fmt.Errorf("mollie get mandate: %w", &mollie.BaseError{Status: 429, Title: "Too Many Requests"})},
	}}
	before := cardReadCounts()
	refreshCardExpiries(context.Background(), store, mollieReads, now, func() time.Time { return now })
	after := cardReadCounts()
	for o, want := range map[string]float64{"card": 1, "no_card": 1, "not_found": 1, "refused": 1, "replaced": 1, "error": 3} {
		if got := after[o] - before[o]; got != want {
			t.Errorf("reads{outcome=%q} rose by %v, want %v", o, got, want)
		}
	}

	if !store.before.Equal(now.Add(-24*time.Hour)) || store.limit != cardExpiryReadsPerPass {
		t.Errorf("due list asked with checkedBefore %v limit %d, want a day before the pass and %d", store.before, store.limit, cardExpiryReadsPerPass)
	}
	if len(mollieReads.asked) != len(store.due) {
		t.Errorf("Mollie asked %v, want every due mandate once", mollieReads.asked)
	}
	want := []string{
		"org-card mdt_1 2026-11-30 2026-11-07T09:00:00Z", // a card: its last valid day
		"org-sepa mdt_2 - 2026-11-07T09:00:00Z",          // not a card: read, nothing to warn about
		"org-gone mdt_3 - 2026-11-07T09:00:00Z",          // a mandate Mollie no longer holds: no card
		"org-refused mdt_7 - 2026-11-07T09:00:00Z",       // a refusal asking again will not change: no card, stamped
	}
	if fmt.Sprint(store.recorded) != fmt.Sprint(want) {
		t.Errorf("recorded %v, want %v (a failed read, a 429 and a replaced mandate store nothing)", store.recorded, want)
	}
}

func TestRefreshCardExpiriesReadsNothingWithoutItsList(t *testing.T) {
	store := &fakeCardStore{listErr: errors.New("db down"), due: []database.CardExpiryCheck{{OrganizationID: "org-1", CustomerID: "c", MandateID: "m"}}}
	m := &fakeMandates{}
	now := mustTime("2026-11-07T09:00:00Z")
	refreshCardExpiries(context.Background(), store, m, now, func() time.Time { return now })
	if len(m.asked) != 0 || len(store.recorded) != 0 {
		t.Errorf("a failed list still read %v and recorded %v", m.asked, store.recorded)
	}
}

func TestRefreshCardExpiriesStopsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	nov := civil("2026-11-30")
	store := &fakeCardStore{due: []database.CardExpiryCheck{
		{OrganizationID: "org-1", CustomerID: "c1", MandateID: "m1"},
		{OrganizationID: "org-2", CustomerID: "c2", MandateID: "m2"},
	}}
	m := &fakeMandates{reads: map[string]cardRead{"c1/m1": {expires: &nov}, "c2/m2": {expires: &nov}}, stop: cancel}
	now := mustTime("2026-11-07T09:00:00Z")
	refreshCardExpiries(ctx, store, m, now, func() time.Time { return now })
	if len(m.asked) != 1 {
		t.Errorf("Mollie asked %v after the pass was cancelled, want the first read only", m.asked)
	}
}

// TestRefreshCardExpiriesStopsAtItsTimeBudget: the reads run inside the billing pass's lock, so a pass starts no read
// once cardExpiryPassBudget is spent; the mandates left are the next pass's, and what was read is stored.
func TestRefreshCardExpiriesStopsAtItsTimeBudget(t *testing.T) {
	nov := civil("2026-11-30")
	store := &fakeCardStore{}
	reads := map[string]cardRead{}
	for i := 1; i <= 5; i++ {
		store.due = append(store.due, database.CardExpiryCheck{OrganizationID: fmt.Sprintf("org-%d", i), CustomerID: "c", MandateID: fmt.Sprintf("m%d", i)})
		reads[fmt.Sprintf("c/m%d", i)] = cardRead{expires: &nov}
	}
	now := mustTime("2026-11-07T09:00:00Z")
	clock := now
	// Each read takes a minute: reads start at 0 and 60 seconds into the pass; at 120 the 2-minute budget is spent.
	m := &fakeMandates{reads: reads, took: func() { clock = clock.Add(time.Minute) }}
	refreshCardExpiries(context.Background(), store, m, now, func() time.Time { return clock })
	if fmt.Sprint(m.asked) != "[c/m1 c/m2]" || len(store.recorded) != 2 {
		t.Errorf("Mollie asked %v and %d recorded, want the first two: the budget is spent when the third would start", m.asked, len(store.recorded))
	}
}

// deliverNow is 2026-11-05 12:00 UTC, so a card valid until 30 November has 25 days left.
func cardExpiring(lastDay string) *database.CardExpiring {
	return &database.CardExpiring{OrganizationID: "org-1", MandateID: "mdt_1", CardExpiresOn: civil(lastDay), NextChargeOn: civil("2026-12-03")}
}

func TestDeliverCardExpiringProducesEachStepOnce(t *testing.T) {
	s := &deliverStore{card: cardExpiring("2026-11-30")}
	d := deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.BillingCardExpiring, Step: 1})
	if !d.Produced || len(s.produced) != 1 {
		t.Fatalf("step 1 with 25 days left: delivery %+v produced %+v", d, s.produced)
	}
	e := s.produced[0]
	if e.org != "org-1" || e.typ != notifications.BillingCardExpiring || e.dedupKey != "billing_card_expiring:org-1:mdt_1:2026-11-30:1" ||
		e.link != billingSettingsPath || e.label != "view_billing" || e.toOwner != "" || e.siteID != "" {
		t.Errorf("event = %+v: the type, one key per workspace, mandate, card and step, the billing page, the whole workspace", e)
	}
	if len(e.payload) != 2 || e.payload["card_expires_on"] != "2026-11-30" || e.payload["next_charge_on"] != "2026-12-03" {
		t.Errorf("payload = %v, want the two dates alone", e.payload)
	}
	if err := notifications.ValidatePayload(e.typ, mustJSON(t, e.payload)); err != nil {
		t.Errorf("the payload does not match pulse.billing_card_expiring.v1: %v", err)
	}

	s = &deliverStore{card: cardExpiring("2026-11-12")}
	if d := deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.BillingCardExpiring, Step: 2}); !d.Produced ||
		len(s.produced) != 1 || s.produced[0].dedupKey != "billing_card_expiring:org-1:mdt_1:2026-11-12:2" {
		t.Errorf("step 2 with 7 days left: %+v %+v", d, s.produced)
	}

	// A replacement card that runs out in the same month is another mandate: its own email, not the old card's.
	replacement := cardExpiring("2026-11-30")
	replacement.MandateID = "mdt_2"
	s = &deliverStore{card: replacement}
	if d := deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.BillingCardExpiring, Step: 1}); !d.Produced ||
		len(s.produced) != 1 || s.produced[0].dedupKey != "billing_card_expiring:org-1:mdt_2:2026-11-30:1" {
		t.Errorf("a replacement card with the same last day: %+v %+v, want its own key", d, s.produced)
	}
}

// TestDeliverCardExpiringStepWindows: step 1 from 30 days left to 8, step 2 from 7 to the last day itself; never both
// at once, and nothing once the card's last day has passed.
func TestDeliverCardExpiringStepWindows(t *testing.T) {
	for _, tc := range []struct {
		lastDay string
		step    int
		reason  string // "" = produced
	}{
		{"2026-12-06", 1, SkipTooEarly}, // 31 days
		{"2026-12-05", 1, ""},           // 30
		{"2026-11-13", 1, ""},           // 8
		{"2026-11-12", 1, SkipSuperseded},
		{"2026-11-05", 1, SkipSuperseded},
		{"2026-11-04", 1, SkipNoLongerTrue},
		{"2026-12-05", 2, SkipTooEarly},
		{"2026-11-13", 2, SkipTooEarly}, // 8
		{"2026-11-12", 2, ""},           // 7
		{"2026-11-05", 2, ""},           // 0: its last day
		{"2026-11-04", 2, SkipNoLongerTrue},
	} {
		t.Run(fmt.Sprintf("step %d, card valid until %s", tc.step, tc.lastDay), func(t *testing.T) {
			s := &deliverStore{card: cardExpiring(tc.lastDay)}
			d := deliver(t, s, featurestest.New(), deliverRules(), LifecycleMessage{Type: notifications.BillingCardExpiring, Step: tc.step})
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

func TestDeliverCardExpiringSkipsAndRefuses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		card   *database.CardExpiring
		flags  func(*featurestest.Fake)
		reason string
	}{
		{"no card expires before a charge (a new card, a cancellation)", nil, nil, SkipNoLongerTrue},
		{"its switch", cardExpiring("2026-11-30"), func(f *featurestest.Fake) { f.Set(features.PlanEmailsDisabled, true) }, SkipKillSwitch},
		{"the umbrella", cardExpiring("2026-11-30"), func(f *featurestest.Fake) { f.Set(features.CustomerEmailDisabled, true) }, SkipKillSwitch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flags := featurestest.New()
			if tc.flags != nil {
				tc.flags(flags)
			}
			s := &deliverStore{card: tc.card}
			wantSkipped(t, deliver(t, s, flags, deliverRules(), LifecycleMessage{Type: notifications.BillingCardExpiring, Step: 1}), s, tc.reason)
		})
	}
	for _, step := range []int{0, 3} {
		s := &deliverStore{card: cardExpiring("2026-11-30")}
		if _, err := DeliverLifecycleMessage(context.Background(), s, featurestest.New(), deliverRules(),
			LifecycleMessage{Type: notifications.BillingCardExpiring, OrganizationID: "org-1", Step: step}, deliverNow); !errors.Is(err, ErrLifecycleBadRequest) {
			t.Errorf("step %d: %v, want a bad request", step, err)
		}
	}
	s := &deliverStore{missing: true}
	if _, err := DeliverLifecycleMessage(context.Background(), s, featurestest.New(), deliverRules(),
		LifecycleMessage{Type: notifications.BillingCardExpiring, OrganizationID: "org-1", Step: 1}, deliverNow); !errors.Is(err, database.ErrNoSuchWorkspace) {
		t.Errorf("an unknown workspace: %v", err)
	}
}

// TestSegmentFactTraitsCardNotices: the card journey's facts. card_expiring only for a card that runs out before the
// renewal, and the two waits' instants at 00:00 UTC 30 and 7 days before its last day.
func TestSegmentFactTraitsCardNotices(t *testing.T) {
	now := *tptr("2026-11-05T22:00:00Z")
	got := segmentFactTraits(&database.SegmentFacts{CardExpiresBeforeRenewal: tptr("2026-11-30T00:00:00Z")}, nil, false, now)
	if got["card_expiring"] != true || got["card_notice_1_at"] != "2026-10-31T00:00:00Z" || got["card_notice_2_at"] != "2026-11-23T00:00:00Z" {
		t.Errorf("card valid until 30 November: %v %v %v", got["card_expiring"], got["card_notice_1_at"], got["card_notice_2_at"])
	}
	got = segmentFactTraits(&database.SegmentFacts{}, nil, false, now)
	if got["card_expiring"] != false || got["card_notice_1_at"] != nil || got["card_notice_2_at"] != nil {
		t.Errorf("no card expiring: %v %v %v, want false and two nulls", got["card_expiring"], got["card_notice_1_at"], got["card_notice_2_at"])
	}
}
