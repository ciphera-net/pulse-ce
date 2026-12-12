//go:build !community

package jobs

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/VictorAvelar/mollie-api-go/v4/mollie"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// The billing pass's upgrade retries (billing_upgrade_retry.go), without a database: the decisions are pure functions,
// and the pass runs against an in-memory store whose writes are the same compare-and-sets the SQL makes, and a Mollie
// fake that writes what it is asked into the same log, so the order of claim and charge is observable. The DB-backed
// half (the SQL itself) is billing_upgrade_retry_db_test.go.

var retryNow = time.Date(2026, time.December, 7, 10, 0, 0, 0, time.UTC)

// dueUpgrade is a team on Business 100,000 monthly whose upgrade to Business 250,000 monthly failed and whose retry is
// due an hour ago: active, a mandate, the period ending in 15 days.
func dueUpgrade(f func(*database.OrganizationBilling)) *database.OrganizationBilling {
	due := retryNow.Add(-time.Hour)
	ob := &database.OrganizationBilling{
		OrganizationID: "org-1", BillingCustomerID: "cst_1", BillingSubscriptionID: "sub_1", BillingMandateID: "mdt_1",
		BillingCountry: "BE", PlanID: "business", BillingInterval: "month", PageviewLimit: 100000,
		SubscriptionStatus: billingstate.StatusActive, NextChargeOn: billing.ChargeDateFromTime(retryNow.Add(15 * 24 * time.Hour)),
		LastPaymentID: "tr_renewal",
		PendingPlanID: "business", PendingLimit: 250000, PendingInterval: "month",
		UpgradeRetryAt: &due,
	}
	if f != nil {
		f(ob)
	}
	return ob
}

func TestScreenUpgradeRetry(t *testing.T) {
	later := retryNow.Add(time.Hour)
	cases := []struct {
		name string
		ob   *database.OrganizationBilling
		want upgradeRetryAction
	}{
		{"due, active, a mandate, retries left", dueUpgrade(nil), upgradeRetryPrice},
		{"no billing row", nil, upgradeRetryWait},
		{"no retry scheduled", dueUpgrade(func(ob *database.OrganizationBilling) { ob.UpgradeRetryAt = nil }), upgradeRetryWait},
		{"not due yet", dueUpgrade(func(ob *database.OrganizationBilling) { ob.UpgradeRetryAt = &later }), upgradeRetryWait},
		{"the pending change is gone", dueUpgrade(func(ob *database.OrganizationBilling) { ob.PendingPlanID = "" }), upgradeRetryReset},
		{"past due: waits, never charged", dueUpgrade(func(ob *database.OrganizationBilling) { ob.SubscriptionStatus = billingstate.StatusPastDue }), upgradeRetryWait},
		{"cancelled", dueUpgrade(func(ob *database.OrganizationBilling) { ob.SubscriptionStatus = billingstate.StatusCanceled }), upgradeRetryDrop},
		{"cancelling at the period's end", dueUpgrade(func(ob *database.OrganizationBilling) { ob.CancelAtPeriodEnd = true }), upgradeRetryDrop},
		{"no mandate", dueUpgrade(func(ob *database.OrganizationBilling) { ob.BillingMandateID = "" }), upgradeRetryDrop},
		{"no customer", dueUpgrade(func(ob *database.OrganizationBilling) { ob.BillingCustomerID = "" }), upgradeRetryDrop},
		{"no retries left", dueUpgrade(func(ob *database.OrganizationBilling) { ob.UpgradeRetries = billing.UpgradeRetryLimit }), upgradeRetryDrop},
		{"four retries made, one left", dueUpgrade(func(ob *database.OrganizationBilling) { ob.UpgradeRetries = 4 }), upgradeRetryPrice},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := screenUpgradeRetry(tc.ob, retryNow); got.action != tc.want {
				t.Errorf("action = %v (%s), want %v", got.action, got.reason, tc.want)
			}
		})
	}
}

// TestPriceUpgradeRetry: what a retry charges is the plan change's arithmetic at the retry's own moment, and an upgrade
// whose period has ended, or with nothing due, is dropped.
func TestPriceUpgradeRetry(t *testing.T) {
	in := upgradeRetryInputs{timing: billing.PendingChangeOnPayment, newTotalCents: 2900, newTotalOK: true, paidCents: 1900}
	ob := dueUpgrade(nil)
	want := billing.UpgradeCharge(2900, billing.UpgradeCredit(ob.NextChargeOn, "month", 1900, retryNow))
	got := priceUpgradeRetry(ob, in, retryNow)
	if got.action != upgradeRetryCharge || got.amountCents != want {
		t.Fatalf("decision = %+v, want a charge of %d", got, want)
	}
	if got.amountCents <= 2900-1900 || got.amountCents >= 2900 {
		t.Errorf("charge = %d, want between the price less the whole payment (1000) and the full price (2900)", got.amountCents)
	}
	// A day later the charge is a day's credit more: the day used on the current plan is not credited again.
	if next := priceUpgradeRetry(ob, in, retryNow.Add(24*time.Hour)); next.amountCents <= got.amountCents {
		t.Errorf("a day later the charge is %d, want more than %d", next.amountCents, got.amountCents)
	}

	cases := []struct {
		name string
		ob   *database.OrganizationBilling
		in   upgradeRetryInputs
		want upgradeRetryAction
	}{
		{"a scheduled downgrade is not retried, and is kept", ob, upgradeRetryInputs{timing: billing.PendingChangeOnRenewal, newTotalCents: 900, newTotalOK: true}, upgradeRetryReset},
		{"no price decides the timing", ob, upgradeRetryInputs{timing: "", newTotalCents: 2900, newTotalOK: true}, upgradeRetryDrop},
		{"no price for the pending plan", ob, upgradeRetryInputs{timing: billing.PendingChangeOnPayment}, upgradeRetryDrop},
		{"the period ends today", dueUpgrade(func(ob *database.OrganizationBilling) { ob.NextChargeOn = billing.ChargeDateFromTime(retryNow) }), in, upgradeRetryDrop},
		{"the period ended", dueUpgrade(func(ob *database.OrganizationBilling) {
			ob.NextChargeOn = billing.ChargeDateFromTime(retryNow.Add(-24 * time.Hour))
		}), in, upgradeRetryDrop},
		{"no period", dueUpgrade(func(ob *database.OrganizationBilling) { ob.NextChargeOn = billing.ChargeDate{} }), in, upgradeRetryDrop},
		{"nothing due: the credit covers the price", ob, upgradeRetryInputs{timing: billing.PendingChangeOnPayment, newTotalCents: 100, newTotalOK: true, paidCents: 1900}, upgradeRetryDrop},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := priceUpgradeRetry(tc.ob, tc.in, retryNow); got.action != tc.want {
				t.Errorf("action = %v (%s), want %v", got.action, got.reason, tc.want)
			}
		})
	}
}

func TestUpgradeChargesAt(t *testing.T) {
	up := func(id, status, org string) billing.MolliePaymentSummary {
		return billing.MolliePaymentSummary{ID: id, Status: status, Metadata: billing.UpgradePaymentMetadata(org, "business", "month", 250000)}
	}
	payments := []billing.MolliePaymentSummary{
		up("tr_open", "open", "org-1"), up("tr_pending", "pending", "org-1"), up("tr_auth", "authorized", "org-1"),
		up("tr_paid", "paid", "org-1"), up("tr_failed", "failed", "org-1"), up("tr_expired", "expired", "org-1"),
		up("tr_canceled", "canceled", "org-1"), up("tr_other_org", "pending", "org-2"),
		{ID: "tr_renewal", Status: "pending", Metadata: map[string]string{"org_id": "org-1"}},
	}
	open, paid := upgradeChargesAt(payments, "org-1")
	if strings.Join(open, ",") != "tr_open,tr_pending,tr_auth" || strings.Join(paid, ",") != "tr_paid" {
		t.Errorf("open %v paid %v, want [tr_open tr_pending tr_auth] and [tr_paid]: failed, other teams' and non-upgrade payments left out", open, paid)
	}
}

// ---------- the pass against in-memory fakes ----------

// retryStore is an in-memory upgradeRetryStore whose writes are the compare-and-sets of billing_upgrade_retry.go's SQL.
type retryStore struct {
	rows       map[string]*database.OrganizationBilling
	invoices   map[string]int // provider payment id -> total cents booked
	log        *[]string
	locked     string
	failRecord error
}

func newRetryStore(log *[]string, rows ...*database.OrganizationBilling) *retryStore {
	s := &retryStore{rows: map[string]*database.OrganizationBilling{}, invoices: map[string]int{}, log: log}
	for _, ob := range rows {
		s.rows[ob.OrganizationID] = ob
	}
	return s
}

func (s *retryStore) note(e string) { *s.log = append(*s.log, e) }

func (s *retryStore) ListUpgradeRetriesDue(_ context.Context, now time.Time, limit int) ([]string, error) {
	var ids []string
	for id, ob := range s.rows {
		if ob.UpgradeRetryAt != nil && !ob.UpgradeRetryAt.After(now) && ob.SubscriptionStatus != billingstate.StatusPastDue {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	if len(ids) > limit {
		ids = ids[:limit]
	}
	return ids, nil
}

func (s *retryStore) WithBillingLock(ctx context.Context, orgID string, fn func(ctx context.Context) error) error {
	s.note("lock:" + orgID)
	s.locked = orgID
	defer func() { s.locked = ""; s.note("unlock:" + orgID) }()
	return fn(ctx)
}

func (s *retryStore) GetOrganizationBilling(_ context.Context, orgID string) (*database.OrganizationBilling, error) {
	ob, ok := s.rows[orgID]
	if !ok {
		return nil, nil
	}
	c := *ob
	return &c, nil
}

func (s *retryStore) GetBillingOffer(context.Context, string) (*database.BillingOffer, error) {
	return nil, errors.New("no offers in this store")
}

func (s *retryStore) GetInvoiceTotalByPaymentID(_ context.Context, id string) (int, error) {
	return s.invoices[id], nil
}

func (s *retryStore) PaymentsWithoutInvoice(_ context.Context, ids []string) ([]string, error) {
	var missing []string
	for _, id := range ids {
		if _, ok := s.invoices[id]; !ok {
			missing = append(missing, id)
		}
	}
	return missing, nil
}

func (s *retryStore) ClaimUpgradeRetry(_ context.Context, c database.UpgradeRetryClaim) (bool, error) {
	ob := s.rows[c.OrgID]
	if ob == nil || ob.UpgradeRetryAt == nil || ob.UpgradeRetryAt.After(c.Now) || ob.UpgradeRetries != c.Retries ||
		ob.UpgradeRetries >= c.MaxRetries || ob.PendingPlanID != c.PendingPlanID || ob.PendingLimit != c.PendingLimit ||
		ob.PendingInterval != c.PendingInterval || ob.SubscriptionStatus != billingstate.StatusActive ||
		ob.CancelAtPeriodEnd || ob.BillingMandateID == "" {
		s.note("claim refused:" + c.OrgID)
		return false, nil
	}
	lease := c.LeaseUntil
	ob.UpgradeRetries++
	ob.UpgradeRetryAt, ob.UpgradePaymentID = &lease, nil
	s.note(fmt.Sprintf("claim:%s:%d", c.OrgID, ob.UpgradeRetries))
	return true, nil
}

func (s *retryStore) RecordUpgradePayment(_ context.Context, orgID string, retries int, paymentID string) (bool, error) {
	if s.failRecord != nil {
		return false, s.failRecord
	}
	ob := s.rows[orgID]
	if ob == nil || ob.UpgradeRetries != retries || ob.UpgradePaymentID != nil || ob.PendingPlanID == "" {
		return false, nil
	}
	ob.UpgradePaymentID, ob.UpgradeRetryAt = &paymentID, nil
	s.note("record:" + orgID + ":" + paymentID)
	return true, nil
}

func (s *retryStore) ReleaseUpgradeRetry(_ context.Context, orgID string, retries int, dueAt time.Time) (bool, error) {
	ob := s.rows[orgID]
	if ob == nil || ob.UpgradeRetries != retries || retries <= 0 || ob.UpgradePaymentID != nil || ob.UpgradeRetryAt == nil {
		return false, nil
	}
	ob.UpgradeRetries--
	ob.UpgradeRetryAt = &dueAt
	s.note("release:" + orgID)
	return true, nil
}

func (s *retryStore) ScheduleUpgradeRetry(_ context.Context, r database.UpgradeRetrySchedule) (bool, error) {
	ob := s.rows[r.OrgID]
	if ob == nil || ob.UpgradeRetries != r.Retries || ob.PendingPlanID == "" ||
		(ob.UpgradePaymentID != nil && *ob.UpgradePaymentID != r.PaymentID) {
		return false, nil
	}
	due := r.DueAt
	ob.UpgradeRetryAt, ob.UpgradePaymentID = &due, nil
	s.note("schedule:" + r.OrgID)
	return true, nil
}

func (s *retryStore) DropPendingUpgrade(_ context.Context, d database.UpgradeDrop) (bool, error) {
	ob := s.rows[d.OrgID]
	if ob == nil || ob.PendingPlanID != d.PlanID || ob.PendingLimit != d.Limit || ob.PendingInterval != d.Interval {
		return false, nil
	}
	ob.PendingPlanID, ob.PendingLimit, ob.PendingInterval = "", 0, ""
	ob.UpgradeRetries, ob.UpgradeRetryAt, ob.UpgradePaymentID = 0, nil, nil
	if d.Notify {
		at := time.Now()
		amount := d.AmountCents
		ob.UpgradeRetriesEndedAt, ob.UpgradeRetriesEndedAmountCents = &at, &amount
		s.note("drop-told:" + d.OrgID)
	}
	s.note("drop:" + d.OrgID)
	return true, nil
}

func (s *retryStore) ClearUpgradeRetry(_ context.Context, orgID string) error {
	if ob := s.rows[orgID]; ob != nil {
		ob.UpgradeRetries, ob.UpgradeRetryAt, ob.UpgradePaymentID = 0, nil, nil
	}
	s.note("reset:" + orgID)
	return nil
}

var _ upgradeRetryStore = (*retryStore)(nil)

// retryMollie is the pass's Mollie: the team's payments as Mollie lists them, and each charge asked for, logged.
type retryMollie struct {
	log       *[]string
	payments  []billing.MolliePaymentSummary
	listErr   error
	createErr error
	charges   []retryCharge
	// onCreate runs when a charge is asked for, before it is answered: the test reads the store at that moment.
	onCreate func()
}

type retryCharge struct {
	customerID, mandateID, description, webhookURL string
	amountCents                                    int64
	metadata                                       map[string]string
}

func (m *retryMollie) ListCustomerPayments(context.Context, string, time.Time) ([]billing.MolliePaymentSummary, error) {
	return m.payments, m.listErr
}

func (m *retryMollie) CreateRecurringPayment(_ context.Context, customerID, mandateID string, amountCents int64, description, webhookURL string, metadata map[string]string) (string, error) {
	if m.onCreate != nil {
		m.onCreate()
	}
	m.charges = append(m.charges, retryCharge{customerID, mandateID, description, webhookURL, amountCents, metadata})
	if m.createErr != nil {
		*m.log = append(*m.log, "create failed")
		return "", m.createErr
	}
	id := fmt.Sprintf("tr_retry_%d", len(m.charges))
	*m.log = append(*m.log, "create:"+id)
	return id, nil
}

// retryWorld is one team's row, the store, Mollie and the shared log; pass runs the billing pass's step at now.
type retryWorld struct {
	log    []string
	store  *retryStore
	mollie *retryMollie
	ob     *database.OrganizationBilling
}

func newRetryWorld(ob *database.OrganizationBilling) *retryWorld {
	w := &retryWorld{ob: ob}
	w.store = newRetryStore(&w.log, ob)
	w.store.invoices["tr_renewal"] = 1900 // the current period's payment, booked
	w.mollie = &retryMollie{log: &w.log}
	return w
}

func (w *retryWorld) pass(now time.Time) {
	retryUpgradeCharges(context.Background(), w.store, w.mollie, &config.Config{PulseAppURL: "https://pulse.test"}, now, func() time.Time { return now })
}

func upgradeRetryCount(t *testing.T, outcome string) float64 {
	t.Helper()
	return plainCounterVal(t, metrics.BillingUpgradeRetries.WithLabelValues(outcome))
}

// TestRetryUpgradeChargesClaimsBeforeCharging: a due retry is claimed in the store before Mollie is asked to charge,
// all under the team's billing lock, and the charge's payment is recorded after. At the moment of the charge the claim
// is already written: a crash, a second replica or a second tick finds the retry taken.
//
// MUTATION CHECK: move the claim after the charge, and the claim is not yet written when the charge is asked for.
func TestRetryUpgradeChargesClaimsBeforeCharging(t *testing.T) {
	w := newRetryWorld(dueUpgrade(nil))
	var atCharge database.OrganizationBilling
	var lockedAtCharge string
	w.mollie.onCreate = func() { atCharge, lockedAtCharge = *w.ob, w.store.locked }

	w.pass(retryNow)

	if len(w.mollie.charges) != 1 {
		t.Fatalf("charges = %d, want 1 (log %v)", len(w.mollie.charges), w.log)
	}
	if atCharge.UpgradeRetries != 1 || atCharge.UpgradeRetryAt == nil || !atCharge.UpgradeRetryAt.Equal(retryNow.Add(upgradeRetryClaimLease)) {
		t.Errorf("when the charge was asked for the row read retries %d, retry_at %v: want the claim written first (1, the lease's end)",
			atCharge.UpgradeRetries, atCharge.UpgradeRetryAt)
	}
	if lockedAtCharge != "org-1" {
		t.Errorf("the charge was asked for outside the team's billing lock (held: %q)", lockedAtCharge)
	}
	if want := "lock:org-1 claim:org-1:1 create:tr_retry_1 record:org-1:tr_retry_1 unlock:org-1"; strings.Join(w.log, " ") != want {
		t.Errorf("log = %q, want %q", strings.Join(w.log, " "), want)
	}
	if w.ob.UpgradeRetries != 1 || w.ob.UpgradeRetryAt != nil || upgradePaymentText(w.ob.UpgradePaymentID) != "tr_retry_1" {
		t.Errorf("after the charge: retries %d, retry_at %v, payment %q; want 1, none due, tr_retry_1",
			w.ob.UpgradeRetries, w.ob.UpgradeRetryAt, upgradePaymentText(w.ob.UpgradePaymentID))
	}
}

// TestRetryUpgradeChargesChargesOnce: a charged retry is not due again, however many passes follow; and a second runner
// that read the row before the first claimed it (a second replica, a redelivered tick) is refused by the claim and
// charges nothing.
func TestRetryUpgradeChargesChargesOnce(t *testing.T) {
	w := newRetryWorld(dueUpgrade(nil))
	w.pass(retryNow)
	w.pass(retryNow.Add(30 * time.Minute))
	w.pass(retryNow.Add(3 * time.Hour))
	if len(w.mollie.charges) != 1 {
		t.Fatalf("charges over three passes = %d, want 1 (log %v)", len(w.mollie.charges), w.log)
	}

	// The second runner: both read the row while the retry was due; the first claims and charges.
	w = newRetryWorld(dueUpgrade(nil))
	stale, _ := w.store.GetOrganizationBilling(context.Background(), "org-1")
	cfg := &config.Config{PulseAppURL: "https://pulse.test"}
	for i := 0; i < 2; i++ {
		if err := chargeUpgradeRetry(context.Background(), w.store, w.mollie, cfg, stale, 1000, retryNow); err != nil {
			t.Fatalf("runner %d: %v", i, err)
		}
	}
	if len(w.mollie.charges) != 1 {
		t.Errorf("two runners on one stale read charged %d times, want 1 (log %v)", len(w.mollie.charges), w.log)
	}
}

// TestRetryUpgradeChargesMollieDownGivesTheClaimBack: Mollie could not be reached for the charge. The claim is given
// back, the retry not counted and due at the next pass, which charges it as the same retry.
//
// MUTATION CHECK: count the retry on a Mollie error (schedule it instead of releasing), and the retries read 1.
func TestRetryUpgradeChargesMollieDownGivesTheClaimBack(t *testing.T) {
	w := newRetryWorld(dueUpgrade(func(ob *database.OrganizationBilling) { ob.UpgradeRetries = 2 }))
	w.mollie.createErr = errors.New("mollie create recurring payment: http_error: dial tcp: i/o timeout")
	deferred, scheduled := upgradeRetryCount(t, metrics.UpgradeRetryDeferred), upgradeRetryCount(t, metrics.UpgradeRetryScheduled)

	w.pass(retryNow)

	if len(w.mollie.charges) != 1 {
		t.Fatalf("charges asked for = %d, want 1", len(w.mollie.charges))
	}
	if w.ob.UpgradeRetries != 2 || w.ob.UpgradeRetryAt == nil || !w.ob.UpgradeRetryAt.Equal(retryNow) || w.ob.UpgradePaymentID != nil {
		t.Errorf("after Mollie failed: retries %d, retry_at %v, payment %q; want 2 (not counted), due at the next pass, none",
			w.ob.UpgradeRetries, w.ob.UpgradeRetryAt, upgradePaymentText(w.ob.UpgradePaymentID))
	}
	if d := upgradeRetryCount(t, metrics.UpgradeRetryDeferred) - deferred; d != 1 {
		t.Errorf("deferred counted %v, want 1", d)
	}
	if s := upgradeRetryCount(t, metrics.UpgradeRetryScheduled) - scheduled; s != 0 {
		t.Errorf("scheduled counted %v, want 0: Mollie being down is not a failed retry", s)
	}

	w.mollie.createErr = nil
	w.pass(retryNow.Add(time.Hour))
	if len(w.mollie.charges) != 2 || w.ob.UpgradeRetries != 3 || upgradePaymentText(w.ob.UpgradePaymentID) != "tr_retry_2" {
		t.Errorf("the next pass: charges %d, retries %d, payment %q; want the third retry charged (2, 3, tr_retry_2)",
			len(w.mollie.charges), w.ob.UpgradeRetries, upgradePaymentText(w.ob.UpgradePaymentID))
	}
}

// TestRetryUpgradeChargesRefusalCountsAFailedRetry: Mollie refused the charge (a definite 4xx): the retry counts as
// failed, the next is due a day later, and a refused last retry drops the upgrade.
func TestRetryUpgradeChargesRefusalCountsAFailedRetry(t *testing.T) {
	refused := &mollie.BaseError{Status: 422, Title: "Unprocessable Entity", Detail: "The mandate is invalid"}
	w := newRetryWorld(dueUpgrade(nil))
	w.mollie.createErr = refused
	w.pass(retryNow)
	if w.ob.UpgradeRetries != 1 || w.ob.UpgradeRetryAt == nil || !w.ob.UpgradeRetryAt.Equal(retryNow.Add(24*time.Hour)) || w.ob.PendingPlanID == "" {
		t.Errorf("after a refusal: retries %d, retry_at %v, pending %q; want 1, a day later, kept", w.ob.UpgradeRetries, w.ob.UpgradeRetryAt, w.ob.PendingPlanID)
	}

	givenUp := upgradeRetryCount(t, metrics.UpgradeRetryGivenUp)
	w = newRetryWorld(dueUpgrade(func(ob *database.OrganizationBilling) { ob.UpgradeRetries = 4 }))
	w.mollie.createErr = refused
	w.pass(retryNow)
	if w.ob.PendingPlanID != "" || w.ob.UpgradeRetries != 0 || w.ob.UpgradeRetryAt != nil || w.ob.PlanID != "business" || w.ob.PageviewLimit != 100000 {
		t.Errorf("a refused last retry: pending %q, retries %d, retry_at %v, plan %s/%d; want the upgrade dropped and the plan kept",
			w.ob.PendingPlanID, w.ob.UpgradeRetries, w.ob.UpgradeRetryAt, w.ob.PlanID, w.ob.PageviewLimit)
	}
	if g := upgradeRetryCount(t, metrics.UpgradeRetryGivenUp) - givenUp; g != 1 {
		t.Errorf("given_up counted %v, want 1", g)
	}
}

// TestRetryUpgradeChargesNeverWhileMollieHoldsACharge: before it claims, the pass asks Mollie for the team's upgrade
// charges. One still open, or paid and not booked yet (its webhook not processed), means the upgrade may be paid or on
// its way: nothing is claimed or charged, and the retry stays due. A failed one, a booked one, or another team's, do
// not hold it back; Mollie unreadable holds it back too.
func TestRetryUpgradeChargesNeverWhileMollieHoldsACharge(t *testing.T) {
	charge := func(id, status, org string) billing.MolliePaymentSummary {
		return billing.MolliePaymentSummary{ID: id, Status: status, Metadata: billing.UpgradePaymentMetadata(org, "business", "month", 250000)}
	}
	cases := []struct {
		name     string
		payments []billing.MolliePaymentSummary
		booked   []string
		listErr  error
		charged  bool
	}{
		{"an open upgrade charge", []billing.MolliePaymentSummary{charge("tr_open", "pending", "org-1")}, nil, nil, false},
		{"a paid upgrade charge not booked yet", []billing.MolliePaymentSummary{charge("tr_paid", "paid", "org-1")}, nil, nil, false},
		{"Mollie cannot be read", nil, nil, errors.New("mollie list customer payments: 503"), false},
		{"a paid upgrade charge that is booked", []billing.MolliePaymentSummary{charge("tr_paid", "paid", "org-1")}, []string{"tr_paid"}, nil, true},
		{"a failed upgrade charge", []billing.MolliePaymentSummary{charge("tr_failed", "failed", "org-1")}, nil, nil, true},
		{"another team's open charge", []billing.MolliePaymentSummary{charge("tr_other", "pending", "org-2")}, nil, nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newRetryWorld(dueUpgrade(nil))
			w.mollie.payments, w.mollie.listErr = tc.payments, tc.listErr
			for _, id := range tc.booked {
				w.store.invoices[id] = 2900
			}
			w.pass(retryNow)
			if got := len(w.mollie.charges) == 1; got != tc.charged {
				t.Fatalf("charged = %v, want %v (log %v)", got, tc.charged, w.log)
			}
			if !tc.charged {
				if w.ob.UpgradeRetries != 0 || w.ob.UpgradeRetryAt == nil || w.ob.UpgradeRetryAt.After(retryNow) {
					t.Errorf("held back: retries %d, retry_at %v; want nothing claimed and the retry still due", w.ob.UpgradeRetries, w.ob.UpgradeRetryAt)
				}
				for _, e := range w.log {
					if strings.HasPrefix(e, "claim") {
						t.Errorf("held back, yet the store saw %q", e)
					}
				}
			}
		})
	}
}

// TestRetryUpgradeChargesChargesWhatTheFirstChargeWould: the retry is the first charge again, re-priced at its own
// moment: the new plan's price less what is left of the period's payment, on the team's stored mandate, with the first
// charge's description and metadata (so a paid retry applies through handleProrationPaid unchanged).
func TestRetryUpgradeChargesChargesWhatTheFirstChargeWould(t *testing.T) {
	w := newRetryWorld(dueUpgrade(nil))
	w.pass(retryNow)
	if len(w.mollie.charges) != 1 {
		t.Fatalf("charges = %d, want 1", len(w.mollie.charges))
	}
	c := w.mollie.charges[0]
	list, _ := billing.GetPriceCentsOK("business", 250000, "month")
	_, _, newTotal := billing.ChargeForListPrice(list, billing.VATDomestic, "BE", false)
	want := billing.UpgradeCharge(newTotal, billing.UpgradeCredit(w.ob.NextChargeOn, "month", 1900, retryNow))
	if c.amountCents != want {
		t.Errorf("amount = %d, want %d: the new price (%d) less what is left at the retry of the 1900 paid", c.amountCents, want, newTotal)
	}
	if c.customerID != "cst_1" || c.mandateID != "mdt_1" || c.webhookURL != "https://pulse.test/api/webhooks/mollie" {
		t.Errorf("charged customer %q on mandate %q, webhook %q; want cst_1 on its stored mdt_1", c.customerID, c.mandateID, c.webhookURL)
	}
	if c.description != billing.UpgradePaymentDescription("business") {
		t.Errorf("description = %q, want the first charge's", c.description)
	}
	wantMeta := billing.UpgradePaymentMetadata("org-1", "business", "month", 250000)
	if len(c.metadata) != len(wantMeta) {
		t.Fatalf("metadata = %v, want %v", c.metadata, wantMeta)
	}
	for k, v := range wantMeta {
		if c.metadata[k] != v {
			t.Errorf("metadata[%q] = %q, want %q", k, c.metadata[k], v)
		}
	}
}

// TestRetryUpgradeChargesChargesNoOneItMustNot: who the pass never charges, and what it leaves behind.
//
// MUTATION CHECK: drop the pending-change check, the status check or the mandate check from screenUpgradeRetry, and a
// case here is charged.
func TestRetryUpgradeChargesChargesNoOneItMustNot(t *testing.T) {
	later := retryNow.Add(time.Hour)
	cases := []struct {
		name string
		ob   *database.OrganizationBilling
		// what the row holds afterwards
		pendingKept, retryKept bool
	}{
		{"the pending change is gone", dueUpgrade(func(ob *database.OrganizationBilling) {
			ob.PendingPlanID, ob.PendingLimit, ob.PendingInterval = "", 0, ""
		}), false, false},
		{"past due: its renewal failed, Mollie retries that", dueUpgrade(func(ob *database.OrganizationBilling) { ob.SubscriptionStatus = billingstate.StatusPastDue }), true, true},
		{"cancelled", dueUpgrade(func(ob *database.OrganizationBilling) { ob.SubscriptionStatus = billingstate.StatusCanceled }), false, false},
		{"cancelling at the period's end", dueUpgrade(func(ob *database.OrganizationBilling) { ob.CancelAtPeriodEnd = true }), false, false},
		{"no mandate", dueUpgrade(func(ob *database.OrganizationBilling) { ob.BillingMandateID = "" }), false, false},
		{"not due", dueUpgrade(func(ob *database.OrganizationBilling) { ob.UpgradeRetryAt = &later }), true, true},
		{"the period ended", dueUpgrade(func(ob *database.OrganizationBilling) {
			ob.NextChargeOn = billing.ChargeDateFromTime(retryNow.Add(-2 * time.Hour))
		}), false, false},
		{"a scheduled downgrade with retry state: the downgrade is kept", dueUpgrade(func(ob *database.OrganizationBilling) {
			ob.PendingLimit = 50000
		}), true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newRetryWorld(tc.ob)
			w.pass(retryNow)
			if len(w.mollie.charges) != 0 {
				t.Fatalf("charged %d times, want never (log %v)", len(w.mollie.charges), w.log)
			}
			if got := w.ob.PendingPlanID != ""; got != tc.pendingKept {
				t.Errorf("pending change kept = %v, want %v", got, tc.pendingKept)
			}
			if got := w.ob.UpgradeRetryAt != nil; got != tc.retryKept {
				t.Errorf("retry kept = %v, want %v", got, tc.retryKept)
			}
		})
	}
}

// TestRetryUpgradeChargesAClaimWithNoRecordedPayment: the charge was created but its payment never recorded (a crash
// between the two, here a failed write). The claim's lease keeps the pass away for an hour; after it, the pass asks
// Mollie first and charges nothing while that charge is open, then charges the next retry once Mollie says it failed.
func TestRetryUpgradeChargesAClaimWithNoRecordedPayment(t *testing.T) {
	w := newRetryWorld(dueUpgrade(nil))
	w.store.failRecord = errors.New("connection reset")
	w.pass(retryNow)
	if len(w.mollie.charges) != 1 || w.ob.UpgradeRetries != 1 || w.ob.UpgradePaymentID != nil {
		t.Fatalf("first pass: charges %d, retries %d, payment %q; want one charge, its payment unrecorded", len(w.mollie.charges), w.ob.UpgradeRetries, upgradePaymentText(w.ob.UpgradePaymentID))
	}
	w.store.failRecord = nil

	w.pass(retryNow.Add(30 * time.Minute)) // inside the lease
	open := billing.MolliePaymentSummary{ID: "tr_retry_1", Status: "pending", Metadata: billing.UpgradePaymentMetadata("org-1", "business", "month", 250000)}
	w.mollie.payments = []billing.MolliePaymentSummary{open}
	w.pass(retryNow.Add(2 * time.Hour)) // after it, the charge still open at Mollie
	if len(w.mollie.charges) != 1 {
		t.Fatalf("charges while the unrecorded one is open = %d, want 1 (log %v)", len(w.mollie.charges), w.log)
	}

	open.Status = "failed"
	w.mollie.payments = []billing.MolliePaymentSummary{open}
	w.pass(retryNow.Add(3 * time.Hour))
	if len(w.mollie.charges) != 2 || w.ob.UpgradeRetries != 2 || upgradePaymentText(w.ob.UpgradePaymentID) != "tr_retry_2" {
		t.Errorf("once Mollie says it failed: charges %d, retries %d, payment %q; want the next retry (2, 2, tr_retry_2)",
			len(w.mollie.charges), w.ob.UpgradeRetries, upgradePaymentText(w.ob.UpgradePaymentID))
	}
}

// upgradePaymentText is a row's upgrade_payment_id as a test message words it: the payment named, or "none" (nil).
func upgradePaymentText(p *string) string {
	if p == nil {
		return "none"
	}
	return *p
}
