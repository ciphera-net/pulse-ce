//go:build !community

package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// The retries-ended email's step in the billing pass (billing_retries_ended.go), against an in-memory billing row.

// endedFlags is a features.Flags whose kill switches are engaged as listed; every other answer is false.
type endedFlags struct{ engaged map[string]bool }

func (f endedFlags) Enabled(string, features.Subject) bool { return false }
func (f endedFlags) EnabledFor(features.Subject) []string  { return []string{} }
func (f endedFlags) Ready() bool                           { return true }
func (f endedFlags) WaitReady(context.Context) bool        { return true }
func (f endedFlags) Disabled(flag string, _ bool) bool     { return f.engaged[flag] }
func (f endedFlags) Close() error                          { return nil }
func released() features.Flags                             { return endedFlags{} }
func engaged(flag string) features.Flags                   { return endedFlags{engaged: map[string]bool{flag: true}} }

// endedProduce is one CreateAndFanoutEvent call.
type endedProduce struct {
	orgID   string
	typ     notifications.NotificationType
	payload notifications.BillingRetriesEndedPayload
	key     string
	to      []messaging.Subject
	link    string
}

// endedStore holds billing rows in memory, as the database's statements would leave them.
type endedStore struct {
	rows       map[string]*database.OrganizationBilling
	owners     map[string]string
	produced   []endedProduce
	produceErr error
	keys       map[string]bool // what Iris holds: a second produce of one key creates nothing
	writes     []string
	// payments is Mollie's list of the customer's payments; newEndedStore lists one failed try of Pulse's for each team.
	payments []billing.MolliePaymentSummary
	listErr  error
}

func (s *endedStore) ListCustomerPayments(_ context.Context, _ string, _ time.Time) ([]billing.MolliePaymentSummary, error) {
	return s.payments, s.listErr
}

func (s *endedStore) PaymentsWithoutInvoice(_ context.Context, _ []string) ([]string, error) {
	return nil, nil
}

// failedTry is one of Pulse's tries of orgID's failed renewal, made at and failed.
func failedTry(orgID string, at time.Time) billing.MolliePaymentSummary {
	return billing.MolliePaymentSummary{ID: "tr_try_" + orgID, Status: "failed", CreatedAt: at,
		Metadata: map[string]string{"type": billing.PaymentTypeRenewalRetry, "org_id": orgID}}
}

// mollieRetry is a retry of Mollie's own of the failed renewal (a payment of the subscription), made at, with status.
func mollieRetry(status string, at time.Time) billing.MolliePaymentSummary {
	return billing.MolliePaymentSummary{ID: "tr_mollie_retry", Status: status, SubscriptionID: "sub_1", Method: "directdebit",
		CreatedAt: at, Metadata: map[string]string{}}
}

func newEndedStore(rows ...*database.OrganizationBilling) *endedStore {
	s := &endedStore{rows: map[string]*database.OrganizationBilling{}, owners: map[string]string{}, keys: map[string]bool{}}
	for _, ob := range rows {
		s.rows[ob.OrganizationID] = ob
		s.owners[ob.OrganizationID] = "user-owner-" + ob.OrganizationID
		if ob.PaymentFailedAt != nil {
			s.payments = append(s.payments, failedTry(ob.OrganizationID, ob.PaymentFailedAt.Add(24*time.Hour)))
		}
	}
	return s
}

func (s *endedStore) ListRetriesEndedNotices(_ context.Context, limit int) ([]string, error) {
	var ids []string
	for id, ob := range s.rows {
		if (ob.RenewalRetriesEndedAt != nil && ob.RenewalRetriesEndedNotifiedAt == nil) || ob.UpgradeRetriesEndedAt != nil {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	if len(ids) > limit {
		ids = ids[:limit]
	}
	return ids, nil
}

func (s *endedStore) WithBillingLock(ctx context.Context, _ string, fn func(ctx context.Context) error) error {
	return fn(ctx)
}

func (s *endedStore) GetOrganizationBilling(_ context.Context, orgID string) (*database.OrganizationBilling, error) {
	ob := s.rows[orgID]
	if ob == nil {
		return nil, nil
	}
	cp := *ob
	return &cp, nil
}

func (s *endedStore) ClearUpgradeRetriesEnded(_ context.Context, orgID string, at time.Time) (bool, error) {
	ob := s.rows[orgID]
	if ob == nil || ob.UpgradeRetriesEndedAt == nil || !ob.UpgradeRetriesEndedAt.Equal(at) {
		return false, nil
	}
	ob.UpgradeRetriesEndedAt, ob.UpgradeRetriesEndedAmountCents = nil, nil
	s.writes = append(s.writes, "clear:"+orgID)
	return true, nil
}

func (s *endedStore) MarkRenewalRetriesEndedNotified(_ context.Context, orgID string, at time.Time) (bool, error) {
	ob := s.rows[orgID]
	if ob == nil || ob.RenewalRetriesEndedAt == nil || !ob.RenewalRetriesEndedAt.Equal(at) || ob.RenewalRetriesEndedNotifiedAt != nil {
		return false, nil
	}
	now := time.Now()
	ob.RenewalRetriesEndedNotifiedAt = &now
	s.writes = append(s.writes, "notified:"+orgID)
	return true, nil
}

func (s *endedStore) GetTeamOwner(_ context.Context, orgID string) (*database.TeamOwner, error) {
	if id := s.owners[orgID]; id != "" {
		return &database.TeamOwner{UserID: id, Owners: 1}, nil
	}
	return nil, nil
}

func (s *endedStore) CreateAndFanoutEvent(_ context.Context, orgID string, typ notifications.NotificationType, payload json.RawMessage,
	linkURL, _ *string, opts messaging.ProduceOpts) (string, int, error) {
	if s.produceErr != nil {
		return "", 0, s.produceErr
	}
	if err := notifications.ValidatePayload(typ, payload); err != nil {
		return "", 0, err
	}
	var p notifications.BillingRetriesEndedPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return "", 0, err
	}
	link := ""
	if linkURL != nil {
		link = *linkURL
	}
	s.produced = append(s.produced, endedProduce{orgID: orgID, typ: typ, payload: p, key: opts.DedupKey, to: opts.Recipients, link: link})
	if s.keys[opts.DedupKey] {
		return "", 0, nil
	}
	s.keys[opts.DedupKey] = true
	return "evt", 1, nil
}

// sent is how many emails Iris would send: one per distinct key.
func (s *endedStore) sent() int { return len(s.keys) }

var endedNow = time.Date(2026, time.December, 13, 10, 0, 0, 0, time.UTC)

// endedRenewal is a past-due card team whose five tries ended a day ago (EndRenewalRetries left the limit).
func endedRenewal(orgID string, f func(*database.OrganizationBilling)) *database.OrganizationBilling {
	failed := endedNow.Add(-6 * 24 * time.Hour)
	ended := endedNow.Add(-time.Hour)
	cents := int64(1500)
	ob := &database.OrganizationBilling{
		OrganizationID: orgID, BillingCustomerID: "cst_1", BillingSubscriptionID: "sub_1", BillingMandateID: "mdt_1",
		PlanID: "business", BillingInterval: "month", SubscriptionStatus: billingstate.StatusPastDue, PaymentFailedAt: &failed,
		RenewalRetries: billing.RenewalRetryLimit, RenewalRetriesEndedAt: &ended, OpenAmountCents: &cents, OpenAmountCurrency: "EUR",
	}
	if f != nil {
		f(ob)
	}
	return ob
}

// droppedUpgrade is an active team whose pending upgrade was dropped after its retries an hour ago.
func droppedUpgrade(orgID string, f func(*database.OrganizationBilling)) *database.OrganizationBilling {
	dropped := endedNow.Add(-time.Hour)
	cents := int64(2420)
	ob := &database.OrganizationBilling{
		OrganizationID: orgID, BillingCustomerID: "cst_1", BillingSubscriptionID: "sub_1", BillingMandateID: "mdt_1",
		PlanID: "starter", BillingInterval: "month", SubscriptionStatus: billingstate.StatusActive,
		UpgradeRetriesEndedAt: &dropped, UpgradeRetriesEndedAmountCents: &cents,
	}
	if f != nil {
		f(ob)
	}
	return ob
}

// TestRetriesEndedRenewalEmail: a renewal's email goes once, to the owner, with the facts as measured, whatever the
// passes: produced once, stamped, and never produced again; two replicas reading the row before the stamp produce one
// key, so Iris sends one. Pulse's tries ran: pulse_tried true; Mollie gave up and the team never joined: false.
//
// MUTATION CHECK: build the key from now instead of the recorded end, and the two-replica case sends two; drop the stamp
// (MarkRenewalRetriesEndedNotified), and the second pass produces again; derive pulse_tried from anything but the tries,
// and the Mollie case says Pulse tried.
func TestRetriesEndedRenewalEmail(t *testing.T) {
	t.Run("once, to the owner, with the facts", func(t *testing.T) {
		s := newEndedStore(endedRenewal("org-1", nil))
		ProduceRetriesEndedNotices(context.Background(), s, s, released(), 14, endedNow)
		ProduceRetriesEndedNotices(context.Background(), s, s, released(), 14, endedNow.Add(time.Hour))
		if len(s.produced) != 1 {
			t.Fatalf("produced %d times over two passes, want once (stamped after the first)", len(s.produced))
		}
		p := s.produced[0]
		want := notifications.BillingRetriesEndedPayload{Kind: "renewal", AmountCents: 1500, Currency: "EUR",
			FailedOn: "2026-12-07", Deadline: "2026-12-21"}
		if p.payload.Kind != want.Kind || p.payload.AmountCents != want.AmountCents || p.payload.Currency != want.Currency ||
			p.payload.FailedOn != want.FailedOn || p.payload.Deadline != want.Deadline || p.payload.PulseTried == nil || !*p.payload.PulseTried ||
			p.payload.NobodyTried != nil {
			t.Errorf("payload %+v (pulse_tried %v), want %+v with pulse_tried true and no nobody_tried", p.payload, p.payload.PulseTried, want)
		}
		if p.typ != notifications.BillingRetriesEnded || p.link != billingSettingsPath {
			t.Errorf("type %s link %q", p.typ, p.link)
		}
		if len(p.to) != 1 || p.to[0].SubjectType != messaging.SubjectTypeUser || p.to[0].SubjectRef != "user-owner-org-1" {
			t.Errorf("recipients %+v, want the owner alone, by user id", p.to)
		}
		ended := *s.rows["org-1"].RenewalRetriesEndedAt
		if p.key != retriesEndedDedupKey("org-1", "renewal", ended) || !strings.HasPrefix(p.key, "billing_retries_ended:org-1:renewal:") {
			t.Errorf("key %q, want one built from the recorded end", p.key)
		}
	})
	t.Run("two replicas before the stamp send one", func(t *testing.T) {
		row := endedRenewal("org-1", nil)
		a, b := newEndedStore(row), newEndedStore(endedRenewal("org-1", func(ob *database.OrganizationBilling) {
			ob.RenewalRetriesEndedAt = row.RenewalRetriesEndedAt
		}))
		ProduceRetriesEndedNotices(context.Background(), a, a, released(), 14, endedNow)
		ProduceRetriesEndedNotices(context.Background(), b, b, released(), 14, endedNow.Add(11*time.Second))
		if a.produced[0].key != b.produced[0].key {
			t.Errorf("keys %q and %q: two replicas must produce the same key", a.produced[0].key, b.produced[0].key)
		}
	})
	t.Run("Mollie gave up and Pulse never tried", func(t *testing.T) {
		s := newEndedStore(endedRenewal("org-1", func(ob *database.OrganizationBilling) { ob.RenewalRetries = 0 }))
		s.payments = []billing.MolliePaymentSummary{mollieRetry("failed", endedNow.Add(-3*24*time.Hour))}
		ProduceRetriesEndedNotices(context.Background(), s, s, released(), 14, endedNow)
		if len(s.produced) != 1 || s.produced[0].payload.PulseTried == nil || *s.produced[0].payload.PulseTried {
			t.Fatalf("produced %+v, want one with pulse_tried false", s.produced)
		}
	})
}

// TestRetriesEndedRenewalWaits: never while a payment of the open amount may still go through, never after the
// deadline, never for a team that is leaving or whose failure is over, and nothing without an owner; a held email goes
// at the pass after the payment failed, and the record stays for it.
//
// MUTATION CHECK: drop the OpenAmountPaymentInFlight case, and the three in-flight cases send "We will not try it again"
// while a payment is settling; drop the deadline check, and the day-15 case sends.
func TestRetriesEndedRenewalWaits(t *testing.T) {
	inFlight := []struct {
		name string
		set  func(*database.OrganizationBilling)
	}{
		{"a try of Pulse's", func(ob *database.OrganizationBilling) { ob.RenewalRetryPaymentID = "tr_try_5" }},
		{"a Pay now", func(ob *database.OrganizationBilling) {
			started := endedNow.Add(-5 * time.Minute)
			ob.PayNowPaymentID, ob.PayNowStartedAt = "tr_paynow", &started
		}},
		{"Mollie's own retry", func(ob *database.OrganizationBilling) { ob.MollieRetryPaymentID = "tr_mollie_retry" }},
	}
	for _, tc := range inFlight {
		t.Run("held: "+tc.name, func(t *testing.T) {
			ob := endedRenewal("org-1", tc.set)
			s := newEndedStore(ob)
			ProduceRetriesEndedNotices(context.Background(), s, s, released(), 14, endedNow)
			if len(s.produced) != 0 || ob.RenewalRetriesEndedAt == nil || ob.RenewalRetriesEndedNotifiedAt != nil {
				t.Fatalf("produced %d, record %v, stamp %v; want held: nothing produced, the record kept", len(s.produced),
					ob.RenewalRetriesEndedAt, ob.RenewalRetriesEndedNotifiedAt)
			}
			// The payment failed: its webhook cleared what was in flight. The next pass sends.
			ob.RenewalRetryPaymentID, ob.PayNowPaymentID, ob.PayNowStartedAt, ob.MollieRetryPaymentID = "", "", nil, ""
			ProduceRetriesEndedNotices(context.Background(), s, s, released(), 14, endedNow.Add(time.Hour))
			if len(s.produced) != 1 {
				t.Errorf("produced %d after the payment failed, want 1", len(s.produced))
			}
		})
	}
	for _, tc := range []struct {
		name string
		set  func(*database.OrganizationBilling)
		now  time.Time
	}{
		{"after the deadline", nil, endedNow.Add(8 * 24 * time.Hour)},
		{"cancelling", func(ob *database.OrganizationBilling) { ob.CancelAtPeriodEnd = true }, endedNow},
		{"no longer past due", func(ob *database.OrganizationBilling) { ob.SubscriptionStatus = billingstate.StatusActive }, endedNow},
		{"no open amount stored yet", func(ob *database.OrganizationBilling) { ob.OpenAmountCents = nil }, endedNow},
		{"a try still due", func(ob *database.OrganizationBilling) { due := endedNow; ob.RenewalRetryAt = &due }, endedNow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newEndedStore(endedRenewal("org-1", tc.set))
			ProduceRetriesEndedNotices(context.Background(), s, s, released(), 14, tc.now)
			if len(s.produced) != 0 {
				t.Errorf("produced %+v, want nothing", s.produced)
			}
		})
	}
	t.Run("no owner", func(t *testing.T) {
		s := newEndedStore(endedRenewal("org-1", nil))
		delete(s.owners, "org-1")
		ProduceRetriesEndedNotices(context.Background(), s, s, released(), 14, endedNow)
		if len(s.produced) != 0 || s.rows["org-1"].RenewalRetriesEndedNotifiedAt != nil {
			t.Errorf("produced %d, stamp %v; want nothing sent and nothing stamped", len(s.produced), s.rows["org-1"].RenewalRetriesEndedNotifiedAt)
		}
	})
	t.Run("a produce that fails is produced again", func(t *testing.T) {
		s := newEndedStore(endedRenewal("org-1", nil))
		s.produceErr = errors.New("iris: 503")
		ProduceRetriesEndedNotices(context.Background(), s, s, released(), 14, endedNow)
		if s.rows["org-1"].RenewalRetriesEndedNotifiedAt != nil {
			t.Fatal("stamped after a failed produce")
		}
		s.produceErr = nil
		ProduceRetriesEndedNotices(context.Background(), s, s, released(), 14, endedNow.Add(time.Hour))
		if s.sent() != 1 {
			t.Errorf("sent %d, want 1", s.sent())
		}
	})
}

// TestRetriesEndedUpgradeEmail: a dropped upgrade's email goes once, to the owner, with its amount, and its record is
// cleared; a record that can never be sent (7 days old, no amount, a team no longer active or cancelling) is cleared
// unsent.
//
// MUTATION CHECK: skip the clear after the produce, and the second pass produces again; drop the 7-day bound, and the
// stale record is sent.
func TestRetriesEndedUpgradeEmail(t *testing.T) {
	t.Run("once, cleared", func(t *testing.T) {
		s := newEndedStore(droppedUpgrade("org-2", nil))
		ProduceRetriesEndedNotices(context.Background(), s, s, released(), 14, endedNow)
		ProduceRetriesEndedNotices(context.Background(), s, s, released(), 14, endedNow.Add(time.Hour))
		if len(s.produced) != 1 {
			t.Fatalf("produced %d times, want once", len(s.produced))
		}
		p := s.produced[0]
		if p.payload.Kind != "upgrade" || p.payload.AmountCents != 2420 || p.payload.Currency != "EUR" ||
			p.payload.FailedOn != "" || p.payload.Deadline != "" || p.payload.PulseTried != nil {
			t.Errorf("payload %+v, want an upgrade of 2420 EUR and nothing else", p.payload)
		}
		if !strings.HasPrefix(p.key, "billing_retries_ended:org-2:upgrade:") || len(p.to) != 1 || p.to[0].SubjectRef != "user-owner-org-2" {
			t.Errorf("key %q to %+v", p.key, p.to)
		}
		if ob := s.rows["org-2"]; ob.UpgradeRetriesEndedAt != nil {
			t.Errorf("record %v after the produce, want cleared", ob.UpgradeRetriesEndedAt)
		}
	})
	for _, tc := range []struct {
		name string
		set  func(*database.OrganizationBilling)
	}{
		{"older than 7 days", func(ob *database.OrganizationBilling) {
			old := endedNow.Add(-8 * 24 * time.Hour)
			ob.UpgradeRetriesEndedAt = &old
		}},
		{"no amount", func(ob *database.OrganizationBilling) { ob.UpgradeRetriesEndedAmountCents = nil }},
		{"cancelling", func(ob *database.OrganizationBilling) { ob.CancelAtPeriodEnd = true }},
		{"no longer active", func(ob *database.OrganizationBilling) { ob.SubscriptionStatus = billingstate.StatusPastDue }},
	} {
		t.Run("cleared unsent: "+tc.name, func(t *testing.T) {
			s := newEndedStore(droppedUpgrade("org-2", tc.set))
			ProduceRetriesEndedNotices(context.Background(), s, s, released(), 14, endedNow)
			if len(s.produced) != 0 || s.rows["org-2"].UpgradeRetriesEndedAt != nil {
				t.Errorf("produced %d, record %v; want nothing sent and the record cleared", len(s.produced), s.rows["org-2"].UpgradeRetriesEndedAt)
			}
		})
	}
}

// TestRetriesEndedStopsOnTheUmbrellaSwitch: with customer-email-disabled engaged (or no switches at all) nothing is
// produced and nothing is cleared, so every email goes once the switch is released, if it is still due.
//
// MUTATION CHECK: ignore the switch, and the engaged pass produces; clear stale records while stopped, and the upgrade
// record is gone after the engaged pass.
func TestRetriesEndedStopsOnTheUmbrellaSwitch(t *testing.T) {
	for name, flags := range map[string]features.Flags{"engaged": engaged(features.CustomerEmailDisabled), "no switches": nil} {
		t.Run(name, func(t *testing.T) {
			s := newEndedStore(endedRenewal("org-1", nil), droppedUpgrade("org-2", func(ob *database.OrganizationBilling) {
				ob.UpgradeRetriesEndedAmountCents = nil
			}))
			ProduceRetriesEndedNotices(context.Background(), s, s, flags, 14, endedNow)
			if len(s.produced) != 0 || len(s.writes) != 0 {
				t.Fatalf("produced %d, writes %v; want nothing while stopped", len(s.produced), s.writes)
			}
			ProduceRetriesEndedNotices(context.Background(), s, s, released(), 14, endedNow.Add(time.Hour))
			if len(s.produced) != 1 || s.rows["org-2"].UpgradeRetriesEndedAt != nil {
				t.Errorf("after the release: produced %d, upgrade record %v; want the renewal sent and the unsendable upgrade cleared",
					len(s.produced), s.rows["org-2"].UpgradeRetriesEndedAt)
			}
		})
	}
}

// TestRetriesEndedSaysWhoCharged: who charged the failed renewal again is read from Mollie's payments, never from the
// row's try count (the end of the tries leaves it at the limit, and a late join counts days as tries). A failed try of
// Pulse's: "We tried" (pulse_tried true), whatever Mollie did too. Only Mollie's own failed retries: the provider
// sentence (pulse_tried false). Nobody charged it again (the mandate gone at the first try, the renewal not listed, a
// direct debit taken over after day 6, a pending mandate every day): neither sentence is true, so the email says "We
// could not charge your payment method again" (nobody_tried true, pulse_tried left out), counted produced and stamped
// like the others. A payment of the open amount still in progress at Mollie, unrecorded on the row: held. No email
// carries nobody_tried with pulse_tried.
//
// MUTATION CHECK: derive pulse_tried from RenewalRetries again, and the nobody cases send "We tried"; skip the nobody
// case again (count it none_tried and produce nothing), and the five nobody cases fail; drop the hold on Mollie's list,
// and the in-progress case sends while a payment may still go through; drop the declined renewal's exclusion by id from
// billing.RetriedAfterFailure, and the skewed renewal reads as Mollie's retry.
func TestRetriesEndedSaysWhoCharged(t *testing.T) {
	failed := endedNow.Add(-6 * 24 * time.Hour)
	renewal := billing.MolliePaymentSummary{ID: "tr_renewal", Status: "failed", SubscriptionID: "sub_1", Method: "creditcard",
		CreatedAt: failed.Add(-4 * time.Second), Metadata: map[string]string{}}
	took := failed.Add(6*24*time.Hour - time.Hour)
	for _, tc := range []struct {
		name     string
		set      func(*database.OrganizationBilling)
		payments []billing.MolliePaymentSummary
		want     string // "pulse", "mollie", "nobody", "" for nothing sent
		outcome  string
	}{
		{"a try of Pulse's failed", nil, []billing.MolliePaymentSummary{renewal, failedTry("org-1", failed.Add(24*time.Hour))}, "pulse", "produced"},
		{"Pulse's try and Mollie's retry", nil, []billing.MolliePaymentSummary{renewal, mollieRetry("failed", failed.Add(2*time.Hour)),
			failedTry("org-1", failed.Add(3*24*time.Hour))}, "pulse", "produced"},
		{"only Mollie retried", func(ob *database.OrganizationBilling) { ob.RenewalRetries = 0 },
			[]billing.MolliePaymentSummary{renewal, mollieRetry("failed", failed.Add(3*24*time.Hour))}, "mollie", "produced"},
		{"nobody: the mandate was gone at the first try", nil, []billing.MolliePaymentSummary{renewal}, "nobody", "produced"},
		{"nobody: the renewal was not listed", nil, nil, "nobody", "produced"},
		// Mollie's clock a few seconds ahead of ours: the declined renewal's own payment is created after the failure
		// Pulse recorded. It is the renewal, never a retry of it.
		{"nobody: the declined renewal itself, created seconds after the recorded failure", nil,
			[]billing.MolliePaymentSummary{{ID: "tr_renewal", Status: "failed", SubscriptionID: "sub_1", Method: "creditcard",
				CreatedAt: failed.Add(5 * time.Second), Metadata: map[string]string{}}}, "nobody", "produced"},
		{"nobody: a direct debit taken over after day 6", func(ob *database.OrganizationBilling) { ob.RenewalTakeoverAt = &took },
			[]billing.MolliePaymentSummary{renewal}, "nobody", "produced"},
		{"nobody: a pending mandate every day", nil, []billing.MolliePaymentSummary{renewal}, "nobody", "produced"},
		{"a retry of Mollie's in progress, unrecorded", nil, []billing.MolliePaymentSummary{renewal, mollieRetry("pending", endedNow.Add(-time.Hour)),
			failedTry("org-1", failed.Add(24*time.Hour))}, "", "held"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newEndedStore(endedRenewal("org-1", tc.set))
			s.payments = tc.payments
			before := counterValue(t, "renewal", tc.outcome)
			ProduceRetriesEndedNotices(context.Background(), s, s, released(), 14, endedNow)
			if d := counterValue(t, "renewal", tc.outcome) - before; d != 1 {
				t.Errorf("%s counted %v, want 1", tc.outcome, d)
			}
			switch tc.want {
			case "":
				if len(s.produced) != 0 {
					t.Fatalf("produced %+v, want nothing", s.produced)
				}
				if s.rows["org-1"].RenewalRetriesEndedNotifiedAt != nil {
					t.Error("stamped as sent although nothing was sent")
				}
			case "nobody":
				if len(s.produced) != 1 || s.produced[0].payload.NobodyTried == nil || !*s.produced[0].payload.NobodyTried ||
					s.produced[0].payload.PulseTried != nil {
					t.Fatalf("produced %+v, want one with nobody_tried true and no pulse_tried", s.produced)
				}
				if s.rows["org-1"].RenewalRetriesEndedNotifiedAt == nil {
					t.Error("sent and not stamped: the next pass would decide it again")
				}
			default:
				if len(s.produced) != 1 || s.produced[0].payload.PulseTried == nil || *s.produced[0].payload.PulseTried != (tc.want == "pulse") ||
					s.produced[0].payload.NobodyTried != nil {
					t.Fatalf("produced %+v, want one with pulse_tried %v and no nobody_tried", s.produced, tc.want == "pulse")
				}
			}
		})
	}
	t.Run("a list Mollie does not answer decides nothing", func(t *testing.T) {
		s := newEndedStore(endedRenewal("org-1", nil))
		s.listErr = errors.New("mollie list customer payments: 503")
		ProduceRetriesEndedNotices(context.Background(), s, s, released(), 14, endedNow)
		if len(s.produced) != 0 || s.rows["org-1"].RenewalRetriesEndedNotifiedAt != nil {
			t.Errorf("produced %d, stamp %v; want nothing until Mollie answers", len(s.produced), s.rows["org-1"].RenewalRetriesEndedNotifiedAt)
		}
	})
}

// TestRetriesEndedNobodyTriedHolds: the email for a renewal nobody charged again (nobody_tried) goes once, to the owner,
// under the key of the recorded end, and waits or stays unsent exactly as the other versions do: held while a payment
// of the open amount is in flight (on the row, or listed by Mollie), then sent at the pass after it failed; never after
// the deadline, for a team that is cancelling, or once the failure is over; and checked again when Dittofeed hands it
// back. Who charged again is read at the pass that sends it, so a try that was in flight and failed makes it the "We
// tried" email, and Mollie's own failed retry the provider's: nobody_tried is never sent for a renewal somebody charged.
//
// MUTATION CHECK: skip it again when nobody charged (count it none_tried and produce nothing), and every send here
// fails; drop the OpenAmountPaymentInFlight case, and the Pay now on the row sends while it may still go through.
func TestRetriesEndedNobodyTriedHolds(t *testing.T) {
	ctx := context.Background()
	failed := endedNow.Add(-6 * 24 * time.Hour)
	ended := endedNow.Add(-time.Hour)
	declined := billing.MolliePaymentSummary{ID: "tr_renewal", Status: "failed", SubscriptionID: "sub_1", Method: "creditcard",
		CreatedAt: failed.Add(-4 * time.Second), Metadata: map[string]string{}}
	payNow := func(status string) billing.MolliePaymentSummary {
		return billing.MolliePaymentSummary{ID: "tr_paynow", Status: status, CreatedAt: endedNow.Add(-5 * time.Minute),
			Metadata: map[string]string{"type": billing.PaymentTypeDunningCure, "org_id": "org-1"}}
	}
	// nobodyStore holds one team whose failed renewal nobody charged again: Mollie lists the declined renewal alone.
	nobodyStore := func(set func(*database.OrganizationBilling)) *endedStore {
		s := newEndedStore(endedRenewal("org-1", set))
		s.payments = []billing.MolliePaymentSummary{declined}
		return s
	}
	// sentAs checks the one email produced: who charged again ("nobody", "pulse" or "mollie"), never nobody_tried with
	// pulse_tried.
	sentAs := func(t *testing.T, s *endedStore, who string) {
		t.Helper()
		if len(s.produced) != 1 {
			t.Fatalf("produced %d, want 1", len(s.produced))
		}
		p := s.produced[0].payload
		switch who {
		case "nobody":
			if p.NobodyTried == nil || !*p.NobodyTried || p.PulseTried != nil {
				t.Fatalf("payload %+v, want nobody_tried true and no pulse_tried", p)
			}
		default:
			if p.NobodyTried != nil || p.PulseTried == nil || *p.PulseTried != (who == "pulse") {
				t.Fatalf("payload %+v, want pulse_tried %v and no nobody_tried", p, who == "pulse")
			}
		}
	}

	t.Run("once, to the owner, under the recorded end's key", func(t *testing.T) {
		s := nobodyStore(nil)
		before := counterValue(t, "renewal", "produced")
		ProduceRetriesEndedNotices(ctx, s, s, released(), 14, endedNow)
		ProduceRetriesEndedNotices(ctx, s, s, released(), 14, endedNow.Add(time.Hour))
		sentAs(t, s, "nobody")
		p := s.produced[0]
		if p.payload.Kind != "renewal" || p.payload.AmountCents != 1500 || p.payload.Currency != "EUR" ||
			p.payload.FailedOn != "2026-12-07" || p.payload.Deadline != "2026-12-21" {
			t.Errorf("payload %+v, want the renewal's amount and days", p.payload)
		}
		if want := retriesEndedDedupKey("org-1", "renewal", ended); p.key != want {
			t.Errorf("key %q, want %q (the recorded end's)", p.key, want)
		}
		if p.typ != notifications.BillingRetriesEnded || p.link != billingSettingsPath || len(p.to) != 1 ||
			p.to[0].SubjectType != messaging.SubjectTypeUser || p.to[0].SubjectRef != "user-owner-org-1" {
			t.Errorf("type %s link %q to %+v, want the owner alone, by user id, to Billing", p.typ, p.link, p.to)
		}
		if s.rows["org-1"].RenewalRetriesEndedNotifiedAt == nil {
			t.Error("not stamped after the produce")
		}
		if d := counterValue(t, "renewal", "produced") - before; d != 1 {
			t.Errorf("produced counted %v, want 1", d)
		}
	})

	for _, tc := range []struct {
		name   string
		set    func(*database.OrganizationBilling)
		listed []billing.MolliePaymentSummary // Mollie's list while the payment is in flight (nil: the declined renewal alone)
		after  []billing.MolliePaymentSummary // Mollie's list once it failed
		who    string                         // the email the pass after it sends
	}{
		{"a Pay now on the row", func(ob *database.OrganizationBilling) {
			started := endedNow.Add(-5 * time.Minute)
			ob.PayNowPaymentID, ob.PayNowStartedAt = "tr_paynow", &started
		}, nil, []billing.MolliePaymentSummary{declined, payNow("failed")}, "nobody"},
		{"a Pay now Mollie lists in progress", nil, []billing.MolliePaymentSummary{declined, payNow("pending")},
			[]billing.MolliePaymentSummary{declined, payNow("failed")}, "nobody"},
		{"a try of Pulse's on the row", func(ob *database.OrganizationBilling) { ob.RenewalRetryPaymentID = "tr_try_org-1" }, nil,
			[]billing.MolliePaymentSummary{declined, failedTry("org-1", endedNow.Add(-2*time.Hour))}, "pulse"},
		{"Mollie's own retry on the row", func(ob *database.OrganizationBilling) { ob.MollieRetryPaymentID = "tr_mollie_retry" }, nil,
			[]billing.MolliePaymentSummary{declined, mollieRetry("failed", endedNow.Add(-2*time.Hour))}, "mollie"},
	} {
		t.Run("held: "+tc.name, func(t *testing.T) {
			s := nobodyStore(tc.set)
			if tc.listed != nil {
				s.payments = tc.listed
			}
			ProduceRetriesEndedNotices(ctx, s, s, released(), 14, endedNow)
			ob := s.rows["org-1"]
			if len(s.produced) != 0 || ob.RenewalRetriesEndedAt == nil || ob.RenewalRetriesEndedNotifiedAt != nil {
				t.Fatalf("produced %d, record %v, stamp %v; want held: nothing produced, the record kept", len(s.produced),
					ob.RenewalRetriesEndedAt, ob.RenewalRetriesEndedNotifiedAt)
			}
			// The payment failed: its webhook cleared what the row held in flight, and Mollie lists it failed.
			ob.PayNowPaymentID, ob.PayNowStartedAt, ob.RenewalRetryPaymentID, ob.MollieRetryPaymentID = "", nil, "", ""
			s.payments = tc.after
			ProduceRetriesEndedNotices(ctx, s, s, released(), 14, endedNow.Add(time.Hour))
			sentAs(t, s, tc.who)
		})
	}

	for _, tc := range []struct {
		name string
		set  func(*database.OrganizationBilling)
		now  time.Time
	}{
		{"after the deadline", nil, endedNow.Add(8 * 24 * time.Hour)},
		{"cancelling", func(ob *database.OrganizationBilling) { ob.CancelAtPeriodEnd = true }, endedNow},
		{"no longer past due", func(ob *database.OrganizationBilling) { ob.SubscriptionStatus = billingstate.StatusActive }, endedNow},
	} {
		t.Run("not sent: "+tc.name, func(t *testing.T) {
			s := nobodyStore(tc.set)
			ProduceRetriesEndedNotices(ctx, s, s, released(), 14, tc.now)
			if len(s.produced) != 0 || s.rows["org-1"].RenewalRetriesEndedNotifiedAt != nil {
				t.Errorf("produced %+v, stamp %v; want nothing", s.produced, s.rows["org-1"].RenewalRetriesEndedNotifiedAt)
			}
		})
	}

	// The request the routed path stores for it, as CreateAndFanoutEvent builds it, comes back with its key.
	yes := true
	payload, err := json.Marshal(notifications.BillingRetriesEndedPayload{Kind: "renewal", AmountCents: 1500, Currency: "EUR",
		FailedOn: "2026-12-07", Deadline: "2026-12-21", NobodyTried: &yes})
	if err != nil {
		t.Fatal(err)
	}
	if err := notifications.ValidatePayload(notifications.BillingRetriesEnded, payload); err != nil {
		t.Fatalf("the nobody payload %s does not pass the registry: %v", payload, err)
	}
	key := retriesEndedDedupKey("org-1", "renewal", ended)
	request, err := json.Marshal(messaging.CreateEventRequest{TypeKey: string(notifications.BillingRetriesEnded), Product: "pulse",
		Payload: payload, DedupKey: &key})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		set  func(*database.OrganizationBilling)
		want bool // delivered
	}{
		{"still true", nil, true},
		{"cancelling", func(ob *database.OrganizationBilling) { ob.CancelAtPeriodEnd = true }, false},
		{"a Pay now in flight", func(ob *database.OrganizationBilling) {
			started := endedNow.Add(-time.Minute)
			ob.PayNowPaymentID, ob.PayNowStartedAt = "tr_paynow", &started
		}, false},
		{"the team paid in between", func(ob *database.OrganizationBilling) {
			ob.SubscriptionStatus, ob.PaymentFailedAt, ob.RenewalRetriesEndedAt = billingstate.StatusActive, nil, nil
		}, false},
	} {
		t.Run("checked again at delivery: "+tc.name, func(t *testing.T) {
			row := endedRenewal("org-1", func(ob *database.OrganizationBilling) {
				ob.PaymentFailedAt, ob.RenewalRetriesEndedAt = &failed, &ended
				if tc.set != nil {
					tc.set(ob)
				}
			})
			s := &deliverStore{
				routed: map[string]*database.DittofeedMessage{key: {MessageID: key, TypeKey: string(notifications.BillingRetriesEnded),
					OrgID: "org-1", Request: request}},
				billingRows: map[string]*database.OrganizationBilling{"org-1": row},
			}
			if _, err := deliverRoutedMessage(ctx, s, released(), LifecycleMessage{Type: MessageTypeRouted, OrganizationID: "org-1",
				MessageID: key}, endedNow); err != nil {
				t.Fatal(err)
			}
			if delivered := len(s.routedOut) == 1; delivered != tc.want {
				t.Fatalf("delivered %v, want %v", delivered, tc.want)
			}
			if !tc.want && s.routed[key].Outcome != database.DittofeedMessageSkipped {
				t.Errorf("outcome %q, want the message claimed as skipped", s.routed[key].Outcome)
			}
		})
	}
}

// TestRetriesEndedRefusesAContradiction: a decided email that says both that nobody charged the renewal again and who
// did (nobody_tried with pulse_tried, whatever its value), or that has no dedup key, is an error and is never produced.
//
// MUTATION CHECK: drop either check in checkRetriesEndedNotices, and its case passes.
func TestRetriesEndedRefusesAContradiction(t *testing.T) {
	yes, no := true, false
	notice := func(pulse, nobody *bool, key string) []retriesEndedNotice {
		return []retriesEndedNotice{{kind: "renewal", dedupKey: key, payload: notifications.BillingRetriesEndedPayload{
			Kind: "renewal", AmountCents: 1500, Currency: "EUR", FailedOn: "2026-12-07", Deadline: "2026-12-21",
			PulseTried: pulse, NobodyTried: nobody}}}
	}
	for _, tc := range []struct {
		name    string
		notices []retriesEndedNotice
		ok      bool
	}{
		{"Pulse tried", notice(&yes, nil, "k"), true},
		{"only Mollie", notice(&no, nil, "k"), true},
		{"nobody", notice(nil, &yes, "k"), true},
		{"nobody and Pulse", notice(&yes, &yes, "k"), false},
		{"nobody and only Mollie", notice(&no, &yes, "k"), false},
		{"no key", notice(&yes, nil, ""), false},
	} {
		if err := checkRetriesEndedNotices(tc.notices); (err == nil) != tc.ok {
			t.Errorf("%s: error %v, want ok %v", tc.name, err, tc.ok)
		}
	}
}

// counterValue is the retries-ended counter's value for kind and outcome.
func counterValue(t *testing.T, kind, outcome string) float64 {
	t.Helper()
	return plainCounterVal(t, metrics.BillingRetriesEndedNotices.WithLabelValues(kind, outcome))
}

// TestRetriesEndedRoutedIsCheckedAgainAtDelivery: once the type goes through Dittofeed, the email is delivered minutes
// after the billing pass decided it. When it comes back, the team's row is read again: a team that paid in between (its
// failure ended), whose end of the tries was reset, that started cancelling, or with a payment of the open amount now in
// flight gets no email, and the message is claimed as skipped so the safety net never delivers it either. A team whose
// row still matches gets it.
//
// MUTATION CHECK: drop BillingRetriesEnded from messageRechecks, and every skip case delivers.
func TestRetriesEndedRoutedIsCheckedAgainAtDelivery(t *testing.T) {
	failed := endedNow.Add(-6 * 24 * time.Hour)
	ended := endedNow.Add(-time.Hour)
	key := retriesEndedDedupKey("org-1", "renewal", ended)
	for _, tc := range []struct {
		name string
		set  func(*database.OrganizationBilling)
		want bool // delivered
	}{
		{"still true", nil, true},
		{"the team paid in between", func(ob *database.OrganizationBilling) {
			ob.SubscriptionStatus, ob.PaymentFailedAt, ob.RenewalRetriesEndedAt = billingstate.StatusActive, nil, nil
		}, false},
		{"the end of the tries was reset", func(ob *database.OrganizationBilling) { ob.RenewalRetriesEndedAt = nil }, false},
		{"cancelling", func(ob *database.OrganizationBilling) { ob.CancelAtPeriodEnd = true }, false},
		{"a Pay now in flight", func(ob *database.OrganizationBilling) {
			started := endedNow.Add(-time.Minute)
			ob.PayNowPaymentID, ob.PayNowStartedAt = "tr_paynow", &started
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := endedRenewal("org-1", func(ob *database.OrganizationBilling) {
				ob.PaymentFailedAt, ob.RenewalRetriesEndedAt = &failed, &ended
				if tc.set != nil {
					tc.set(ob)
				}
			})
			s := &deliverStore{
				routed: map[string]*database.DittofeedMessage{key: {MessageID: key, TypeKey: string(notifications.BillingRetriesEnded),
					OrgID: "org-1", Request: []byte(`{}`)}},
				billingRows: map[string]*database.OrganizationBilling{"org-1": row},
			}
			d, err := deliverRoutedMessage(context.Background(), s, released(), LifecycleMessage{Type: MessageTypeRouted,
				OrganizationID: "org-1", MessageID: key}, endedNow)
			if err != nil {
				t.Fatal(err)
			}
			delivered := len(s.routedOut) == 1
			if delivered != tc.want {
				t.Fatalf("delivered %v (%+v), want %v", delivered, d, tc.want)
			}
			if !tc.want && (s.routed[key].DeliveredAt == nil || s.routed[key].Outcome != database.DittofeedMessageSkipped) {
				t.Errorf("claim %v outcome %q, want the message claimed as skipped", s.routed[key].DeliveredAt, s.routed[key].Outcome)
			}
		})
	}
}
