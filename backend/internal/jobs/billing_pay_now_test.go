//go:build !community

package jobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/VictorAvelar/mollie-api-go/v4/mollie"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// "Pay now" in the billing pass and the reconciler (migration 321), without a database: the read-back of a Pay now
// whose webhook never came, the open amount filled for a team already past due, and the renewal try held back while a
// Pay now is in flight. Against Postgres with the webhook's own code: internal/api's TestBillingPayNow_ReadBack*.

func payNowMetric(outcome string) float64 {
	m := &dto.Metric{}
	if err := metrics.BillingPayNow.WithLabelValues(outcome).(prometheus.Metric).Write(m); err != nil {
		return -1
	}
	return m.GetCounter().GetValue()
}

// payNowReadBackFake is the read-back's store: the Pay nows to read back, and the row after the webhook's code ran.
type payNowReadBackFake struct {
	due     []database.PayNowToReadBack
	listErr error
	after   map[string]*database.OrganizationBilling
	cutoff  time.Time
}

func (f *payNowReadBackFake) ListPayNowsToReadBack(ctx context.Context, startedBefore time.Time, limit int) ([]database.PayNowToReadBack, error) {
	f.cutoff = startedBefore
	return f.due, f.listErr
}

func (f *payNowReadBackFake) GetOrganizationBilling(ctx context.Context, orgID string) (*database.OrganizationBilling, error) {
	return f.after[orgID], nil
}

// payNowReadBackMollieFake answers GetPayment from a table, by id.
type payNowReadBackMollieFake struct {
	payments map[string]*mollie.Payment
	errs     map[string]error
}

func (m *payNowReadBackMollieFake) GetPayment(ctx context.Context, id string) (*billing.MolliePaymentAccessor, error) {
	if err := m.errs[id]; err != nil {
		return nil, err
	}
	return m.payments[id], nil
}

// payNowWebhookFake records what the read-back handed to the payment webhook's code.
type payNowWebhookFake struct {
	handed []string
	err    error
}

func (w *payNowWebhookFake) ProcessMolliePayment(ctx context.Context, p *billing.MolliePaymentAccessor) (string, error) {
	w.handed = append(w.handed, p.ID)
	return "", w.err
}

func readBackPayment(orgID, id, status, typ string) *mollie.Payment {
	md := map[string]interface{}{"org_id": orgID, "type": typ}
	if typ == billing.PaymentTypeDunningCure {
		md["source"] = billing.PayNowSource
	}
	return &mollie.Payment{ID: id, Status: status, Metadata: md}
}

// TestReadBackPayNows: the billing pass reads back, an hour after it started, each Pay now whose payment is still named
// on the row. One Mollie holds settled (paid, failed, expired, canceled) goes to the payment webhook's own code; one
// still open (a direct debit) is left for the next pass; Mollie not answering leaves it too; a payment that is not this
// team's Pay now, or another one, goes nowhere and is counted for a person.
//
// MUTATION CHECK: hand over every payment read whatever its status, and the pending one is handed over; drop the
// IsPayNow check, and the card change's checkout is handed over.
func TestReadBackPayNows(t *testing.T) {
	now := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	store := &payNowReadBackFake{
		due: []database.PayNowToReadBack{
			{OrgID: "org-paid", PaymentID: "tr_paid"},
			{OrgID: "org-failed", PaymentID: "tr_failed"},
			{OrgID: "org-expired", PaymentID: "tr_expired"},
			{OrgID: "org-canceled", PaymentID: "tr_canceled"},
			{OrgID: "org-pending", PaymentID: "tr_pending"},
			{OrgID: "org-down", PaymentID: "tr_down"},
			{OrgID: "org-cure", PaymentID: "tr_cure"},
			{OrgID: "org-other", PaymentID: "tr_other_team"},
			{OrgID: "org-swap", PaymentID: "tr_asked"},
		},
		after: map[string]*database.OrganizationBilling{},
	}
	cure := readBackPayment("org-cure", "tr_cure", "paid", billing.PaymentTypeDunningCure)
	delete(cure.Metadata.(map[string]interface{}), "source")
	mollieFake := &payNowReadBackMollieFake{
		payments: map[string]*mollie.Payment{
			"tr_paid":       readBackPayment("org-paid", "tr_paid", "paid", billing.PaymentTypeDunningCure),
			"tr_failed":     readBackPayment("org-failed", "tr_failed", "failed", billing.PaymentTypeDunningCure),
			"tr_expired":    readBackPayment("org-expired", "tr_expired", "expired", billing.PaymentTypeDunningCure),
			"tr_canceled":   readBackPayment("org-canceled", "tr_canceled", "canceled", billing.PaymentTypeDunningCure),
			"tr_pending":    readBackPayment("org-pending", "tr_pending", "pending", billing.PaymentTypeDunningCure),
			"tr_cure":       cure,
			"tr_other_team": readBackPayment("org-someone-else", "tr_other_team", "paid", billing.PaymentTypeDunningCure),
			"tr_asked":      readBackPayment("org-swap", "tr_another", "paid", billing.PaymentTypeDunningCure),
		},
		errs: map[string]error{"tr_down": errors.New("connection reset by peer")},
	}
	webhook := &payNowWebhookFake{}
	missed, errs := payNowMetric(metrics.PayNowWebhookMissed), payNowMetric(metrics.PayNowError)

	ReadBackPayNows(context.Background(), store, mollieFake, webhook, now)
	if !store.cutoff.Equal(now.Add(-payNowReadBackAfter)) {
		t.Errorf("listed Pay nows started before %v, want an hour before now", store.cutoff)
	}
	want := []string{"tr_paid", "tr_failed", "tr_expired", "tr_canceled"}
	if len(webhook.handed) != len(want) {
		t.Fatalf("handed to the webhook's code: %v, want %v", webhook.handed, want)
	}
	for i := range want {
		if webhook.handed[i] != want[i] {
			t.Errorf("handed %v, want %v", webhook.handed, want)
		}
	}
	if got := payNowMetric(metrics.PayNowWebhookMissed) - missed; got != 4 {
		t.Errorf("webhook_missed counted %v, want 4", got)
	}
	if got := payNowMetric(metrics.PayNowError) - errs; got != 3 {
		t.Errorf("error counted %v, want 3 (the card change's checkout, another team's payment, another payment)", got)
	}
}

// TestReadBackPayNowsTheWebhookCodeFailsOrLeavesIt: a settled Pay now the webhook's code could not apply, or applied
// while the row still names it, is counted for a person and read back at the next pass; none at all without the code.
func TestReadBackPayNowsTheWebhookCodeFailsOrLeavesIt(t *testing.T) {
	now := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	due := []database.PayNowToReadBack{{OrgID: "org-1", PaymentID: "tr_paid"}}
	payments := &payNowReadBackMollieFake{payments: map[string]*mollie.Payment{
		"tr_paid": readBackPayment("org-1", "tr_paid", "paid", billing.PaymentTypeDunningCure)}}
	for _, tc := range []struct {
		name    string
		webhook PaymentWebhook
		after   *database.OrganizationBilling
	}{
		{"no webhook code wired", nil, nil},
		{"the webhook's code failed", &payNowWebhookFake{err: errors.New("lock timeout")}, nil},
		{"the row still names it after", &payNowWebhookFake{}, &database.OrganizationBilling{OrganizationID: "org-1", PayNowPaymentID: "tr_paid"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &payNowReadBackFake{due: due, after: map[string]*database.OrganizationBilling{"org-1": tc.after}}
			errs := payNowMetric(metrics.PayNowError)
			ReadBackPayNows(context.Background(), store, payments, tc.webhook, now)
			if got := payNowMetric(metrics.PayNowError) - errs; got != 1 {
				t.Errorf("error counted %v, want 1", got)
			}
		})
	}
}

// openAmountFake records the open amounts the reconciler stores.
type openAmountFake struct {
	set []string
}

func (f *openAmountFake) SetOpenAmountIfUnknown(ctx context.Context, orgID string, cents int64, currency string) (bool, error) {
	f.set = append(f.set, orgID)
	return true, nil
}

// TestReconcileOpenAmount: the reconciler's hourly read of a past-due team's subscription stores the amount it states
// as the open amount (when none is known: the statement keeps a known one); nothing for a team not past due, a read of
// another subscription, or one that states no amount.
//
// MUTATION CHECK: drop the past-due check, and the active team gets an open amount.
func TestReconcileOpenAmount(t *testing.T) {
	subject := func(status string) database.ReconcileSubject {
		return database.ReconcileSubject{OrganizationID: "org-" + status, BillingCustomerID: "cst_1", SubscriptionID: "sub_1", SubscriptionStatus: status}
	}
	ended := billing.MollieSchedule{SubscriptionID: "sub_1", Status: "canceled", AmountCents: 2420, Currency: "EUR"}
	for _, tc := range []struct {
		name  string
		s     database.ReconcileSubject
		sched billing.MollieSchedule
		set   bool
	}{
		{"past due", subject(billingstate.StatusPastDue), ended, true},
		{"past due, Mollie still retrying", subject(billingstate.StatusPastDue), billing.MollieSchedule{SubscriptionID: "sub_1", Status: "active", AmountCents: 2420, Currency: "EUR"}, true},
		{"active", subject(billingstate.StatusActive), ended, false},
		{"another subscription read", subject(billingstate.StatusPastDue), billing.MollieSchedule{SubscriptionID: "sub_2", Status: "canceled", AmountCents: 2420, Currency: "EUR"}, false},
		{"no amount stated", subject(billingstate.StatusPastDue), billing.MollieSchedule{SubscriptionID: "sub_1", Status: "canceled"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &openAmountFake{}
			reconcileOpenAmount(context.Background(), store, tc.s, tc.sched)
			if got := len(store.set) == 1; got != tc.set {
				t.Errorf("stored = %v, want %v", got, tc.set)
			}
		})
	}
}

// TestScreenRenewalRetryWaitsForAPayNow: a try due while the team's Pay now is at Mollie, or claimed inside its lease,
// waits for the next pass (it pays the open amount itself); a Pay now claim after its lease no longer holds it.
//
// MUTATION CHECK: drop the PayNowInFlight case from screenRenewalRetry, and the first two cases try.
func TestScreenRenewalRetryWaitsForAPayNow(t *testing.T) {
	at := func(d time.Duration) *time.Time { v := renewalNow.Add(d); return &v }
	for _, tc := range []struct {
		name string
		ob   *database.OrganizationBilling
		want renewalRetryAction
	}{
		{"a Pay now at Mollie", dueRenewalTry(func(ob *database.OrganizationBilling) {
			ob.PayNowStartedAt, ob.PayNowPaymentID = at(-3*time.Hour), "tr_paynow"
		}), renewalRetryWait},
		{"a Pay now claimed inside its lease", dueRenewalTry(func(ob *database.OrganizationBilling) { ob.PayNowStartedAt = at(-10 * time.Minute) }), renewalRetryWait},
		{"a Pay now claimed after its lease", dueRenewalTry(func(ob *database.OrganizationBilling) { ob.PayNowStartedAt = at(-2 * time.Hour) }), renewalRetryTry},
		{"a try at Mollie is still read back first", dueRenewalTry(func(ob *database.OrganizationBilling) {
			ob.RenewalRetryPaymentID, ob.PayNowStartedAt, ob.PayNowPaymentID = "tr_try", at(-time.Minute), "tr_paynow"
		}), renewalRetryReadBack},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := screenRenewalRetry(tc.ob, renewalNow); got.action != tc.want {
				t.Errorf("action = %v (%s), want %v", got.action, got.reason, tc.want)
			}
		})
	}
}

// TestPayNowLooksBackAsFarAsThePass: a Pay now reads the team's payments at Mollie as far back as the billing pass does
// for its tries (the reconciler's window), so the two apply one rule to the same list.
func TestPayNowLooksBackAsFarAsThePass(t *testing.T) {
	if billing.OpenAmountPaymentsLookback != reconcileWindow {
		t.Errorf("Pay now reads %v back, the billing pass %v", billing.OpenAmountPaymentsLookback, reconcileWindow)
	}
}

// mollieRetryFake is reconcileMollieRetry's store: one team's row, its bookings, and the lock, with the SQL's
// compare-and-sets (database.RecordMollieRetryPayment, database.EndMollieRetryPayment).
type mollieRetryFake struct {
	row      *database.OrganizationBilling
	booked   map[string]bool
	locked   bool
	lockedAt []bool // whether the lock was held at each write
	readErr  error
}

func (f *mollieRetryFake) WithBillingLock(ctx context.Context, orgID string, fn func(ctx context.Context) error) error {
	f.locked = true
	defer func() { f.locked = false }()
	return fn(ctx)
}

func (f *mollieRetryFake) GetOrganizationBilling(ctx context.Context, orgID string) (*database.OrganizationBilling, error) {
	if f.readErr != nil {
		return nil, f.readErr
	}
	if f.row == nil {
		return nil, nil
	}
	c := *f.row
	return &c, nil
}

func (f *mollieRetryFake) PaymentsWithoutInvoice(ctx context.Context, ids []string) ([]string, error) {
	var out []string
	for _, id := range ids {
		if !f.booked[id] {
			out = append(out, id)
		}
	}
	return out, nil
}

func (f *mollieRetryFake) RecordMollieRetryPayment(ctx context.Context, orgID string, failedAt time.Time, paymentID string) (bool, error) {
	f.lockedAt = append(f.lockedAt, f.locked)
	r := f.row
	if r.SubscriptionStatus != billingstate.StatusPastDue || r.PaymentFailedAt == nil || !r.PaymentFailedAt.Equal(failedAt) || r.MollieRetryPaymentID == paymentID {
		return false, nil
	}
	r.MollieRetryPaymentID = paymentID
	return true, nil
}

func (f *mollieRetryFake) EndMollieRetryPayment(ctx context.Context, orgID, paymentID string) (bool, error) {
	f.lockedAt = append(f.lockedAt, f.locked)
	if f.row.MollieRetryPaymentID != paymentID {
		return false, nil
	}
	f.row.MollieRetryPaymentID = ""
	return true, nil
}

// mollieRetryListFake answers the reconciler's read of the team's payments, and whether the lock was held then.
type mollieRetryListFake struct {
	payments []billing.MolliePaymentSummary
	err      error
	store    *mollieRetryFake
	reads    int
	unlocked int
}

func (l *mollieRetryListFake) ListCustomerPayments(ctx context.Context, customerID string, since time.Time) ([]billing.MolliePaymentSummary, error) {
	l.reads++
	if !l.store.locked {
		l.unlocked++
	}
	return l.payments, l.err
}

// TestReconcileMollieRetry: the reconciler keeps a past-due team's record of Mollie's own retry of its failed renewal
// true to Mollie's list, under the team's billing lock with the list read inside it: a payment of the subscription Mollie
// holds in progress (or paid and not booked) is recorded, the newest one replacing an older record; a recorded one Mollie
// no longer holds (failed with its webhook lost, say) is forgotten; a team that is not past due, or whose list cannot be
// read, is left as it is.
//
// MUTATION CHECK: read the list outside the lock, and "read under the lock" fails; skip the forgetting branch, and "a
// recorded retry Mollie no longer holds" stays recorded.
func TestReconcileMollieRetry(t *testing.T) {
	failedAt := renewalDeclinedAt
	pastDue := func(marker string) *database.OrganizationBilling {
		f := failedAt
		return &database.OrganizationBilling{OrganizationID: "org-1", BillingCustomerID: "cst_1", BillingSubscriptionID: "sub_1",
			SubscriptionStatus: billingstate.StatusPastDue, PaymentFailedAt: &f, MollieRetryPaymentID: marker}
	}
	retry := func(id, status string, after time.Duration) billing.MolliePaymentSummary {
		p := billing.MolliePaymentSummary{ID: id, Status: status, SubscriptionID: "sub_1", CreatedAt: failedAt.Add(after), Metadata: map[string]string{}}
		if status == "paid" {
			p.PaidAt = failedAt.Add(after + time.Hour)
		}
		return p
	}
	subject := database.ReconcileSubject{OrganizationID: "org-1", BillingCustomerID: "cst_1", SubscriptionID: "sub_1",
		SubscriptionStatus: billingstate.StatusPastDue}
	for _, tc := range []struct {
		name     string
		row      *database.OrganizationBilling
		subject  database.ReconcileSubject
		payments []billing.MolliePaymentSummary
		booked   map[string]bool
		listErr  error
		want     string
		reads    int
	}{
		{"a retry pending is recorded", pastDue(""), subject, []billing.MolliePaymentSummary{declinedRenewalOf("sub_1"), retry("tr_r1", "pending", 24*time.Hour)}, nil, nil, "tr_r1", 1},
		{"a retry paid and not booked is recorded", pastDue(""), subject, []billing.MolliePaymentSummary{retry("tr_r1", "paid", 24*time.Hour)}, nil, nil, "tr_r1", 1},
		{"a newer retry replaces the record", pastDue("tr_r1"), subject, []billing.MolliePaymentSummary{
			retry("tr_r1", "failed", 24*time.Hour), retry("tr_r2", "pending", 48*time.Hour)}, nil, nil, "tr_r2", 1},
		{"a recorded retry Mollie no longer holds is forgotten", pastDue("tr_r1"), subject, []billing.MolliePaymentSummary{
			retry("tr_r1", "failed", 24*time.Hour)}, nil, nil, "", 1},
		{"a recorded retry paid and booked is forgotten", pastDue("tr_r1"), subject, []billing.MolliePaymentSummary{
			retry("tr_r1", "paid", 24*time.Hour)}, map[string]bool{"tr_r1": true}, nil, "", 1},
		{"nothing held, nothing recorded", pastDue(""), subject, []billing.MolliePaymentSummary{declinedRenewalOf("sub_1")}, nil, nil, "", 1},
		{"the list cannot be read: left as it is", pastDue("tr_r1"), subject, nil, nil, errors.New("mollie: 503"), "tr_r1", 1},
		{"an active subject is not read", pastDue(""), database.ReconcileSubject{OrganizationID: "org-1", BillingCustomerID: "cst_1",
			SubscriptionID: "sub_1", SubscriptionStatus: billingstate.StatusActive}, []billing.MolliePaymentSummary{retry("tr_r1", "pending", time.Hour)}, nil, nil, "", 0},
		{"a customer from before Mollie is not read", pastDue(""), database.ReconcileSubject{OrganizationID: "org-1", BillingCustomerID: "cb_old",
			SubscriptionID: "sub_1", SubscriptionStatus: billingstate.StatusPastDue}, []billing.MolliePaymentSummary{retry("tr_r1", "pending", time.Hour)}, nil, nil, "", 0},
		{"a row no longer past due is not read", func() *database.OrganizationBilling {
			ob := pastDue("")
			ob.SubscriptionStatus, ob.PaymentFailedAt = billingstate.StatusActive, nil
			return ob
		}(), subject, []billing.MolliePaymentSummary{retry("tr_r1", "pending", time.Hour)}, nil, nil, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &mollieRetryFake{row: tc.row, booked: tc.booked}
			lister := &mollieRetryListFake{payments: tc.payments, err: tc.listErr, store: store}
			reconcileMollieRetry(context.Background(), store, lister, tc.subject, renewalNow)
			if store.row.MollieRetryPaymentID != tc.want {
				t.Errorf("recorded %q, want %q", store.row.MollieRetryPaymentID, tc.want)
			}
			if lister.reads != tc.reads {
				t.Errorf("payments read %d times, want %d", lister.reads, tc.reads)
			}
			if lister.unlocked != 0 {
				t.Errorf("the payments were read outside the team's billing lock %d times", lister.unlocked)
			}
			for _, locked := range store.lockedAt {
				if !locked {
					t.Error("the record was written outside the team's billing lock")
				}
			}
		})
	}
}

// declinedRenewalOf is a team's declined renewal of subscriptionID as Mollie lists it.
func declinedRenewalOf(subscriptionID string) billing.MolliePaymentSummary {
	r := declinedRenewal()
	r.SubscriptionID = subscriptionID
	return r
}

// TestRetryRenewalChargesNeverWhileMollieHoldsItsOwnRetry: Pulse's tries run only once Mollie's subscription has ended,
// yet a retry Mollie made before it ended (a Pay now cancels a live subscription, and a direct debit Mollie made just
// before is still settling) can still be paid. While Mollie holds such a payment of the subscription in progress, or paid
// and not booked, the pass makes no try: nothing claimed, the try still due. A failed one holds nothing.
//
// MUTATION CHECK: leave Mollie's retries out of OpenAmountPaymentsHeld, and the in-progress cases are charged.
func TestRetryRenewalChargesNeverWhileMollieHoldsItsOwnRetry(t *testing.T) {
	for _, tc := range []struct {
		name    string
		retry   billing.MolliePaymentSummary
		booked  bool
		charged bool
	}{
		{"pending", billing.MolliePaymentSummary{ID: "tr_mollie", Status: "pending", SubscriptionID: "sub_1", CreatedAt: renewalDeclinedAt.Add(2 * time.Hour)}, false, false},
		{"paid, not booked", billing.MolliePaymentSummary{ID: "tr_mollie", Status: "paid", SubscriptionID: "sub_1",
			CreatedAt: renewalDeclinedAt.Add(2 * time.Hour), PaidAt: renewalDeclinedAt.Add(3 * time.Hour)}, false, false},
		{"failed", billing.MolliePaymentSummary{ID: "tr_mollie", Status: "failed", SubscriptionID: "sub_1", CreatedAt: renewalDeclinedAt.Add(2 * time.Hour)}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newRenewalWorld(dueRenewalTry(nil))
			w.mollie.payments = append(w.mollie.payments, tc.retry)
			if tc.booked {
				w.store.invoices[tc.retry.ID] = 1500
			}
			w.pass(renewalNow)
			if got := len(w.mollie.charges) == 1; got != tc.charged {
				t.Fatalf("charged = %v, want %v (log %v)", got, tc.charged, w.log)
			}
			if !tc.charged && (w.ob.RenewalRetries != 0 || w.ob.RenewalRetryAt == nil || w.ob.RenewalRetryAt.After(renewalNow)) {
				t.Errorf("held back: tries %d, retry_at %v; want nothing claimed and the try still due", w.ob.RenewalRetries, w.ob.RenewalRetryAt)
			}
		})
	}
}
