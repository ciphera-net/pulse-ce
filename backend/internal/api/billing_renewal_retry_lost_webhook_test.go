//go:build !community

package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/jobs"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// A renewal try whose webhook never comes, against Postgres: the billing pass (jobs.RetryRenewalCharges) reads the try
// back at Mollie after its lease and hands it to the payment webhook's own code (MolliePaymentProcessor), which books it
// once; the webhook arriving after that, or twice, changes nothing. DB-backed and named *Billing*, so CI's
// `-run 'Billing'` selection runs them. The pass's decisions without a database are internal/jobs'
// TestRetryRenewalCharges*WebhookNeverCame and the tests beside them.

// lostWebhookConfig is the configuration the pass and the processor run with in these tests.
func lostWebhookConfig() *config.Config {
	return &config.Config{PulseAppURL: "https://pulse.test", FrontendURL: "https://pulse.test"}
}

// newTestPaymentProcessor is the processor with the webhook router's collaborators (newWebhookRouter).
func newTestPaymentProcessor(db *database.Client) *MolliePaymentProcessor {
	return NewMolliePaymentProcessor(db, lostWebhookConfig(), nil, nil, nil, nil, func(string) {}, nil)
}

// invoicesFor counts the invoice mirrors booked for a payment.
func invoicesFor(t *testing.T, db *database.Client, paymentID string) int {
	t.Helper()
	var n int
	if err := db.GetDB().QueryRowContext(context.Background(), `SELECT count(*) FROM invoices WHERE provider_payment_id = $1`, paymentID).Scan(&n); err != nil {
		t.Fatalf("count invoices: %v", err)
	}
	return n
}

// TestBillingRenewalRetry_LostWebhookIsBookedOnceByThePass: a paid try's webhook never comes. After the try's lease the
// billing pass reads it back at Mollie, by the id the row names, and the webhook's own code books it: the plan restored
// on a new subscription, one invoice, the claim done, counted webhook_missed. The webhook then arrives, twice: each is a
// duplicate of the done claim and changes nothing. A later pass finds nothing to do.
//
// MUTATION CHECK: hand the try to the webhook's code without its claim (the claim ledger skipped in
// handleRenewalRetryPaid), and the late webhook starts a second subscription.
func TestBillingRenewalRetry_LostWebhookIsBookedOnceByThePass(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	dueOn := billing.ChargeDateFromTime(time.Now().Add(-26 * time.Hour))
	seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, dueOn)
	markPastDue(t, db, orgID, 26*time.Hour)
	cleanNotices(t, db, orgID)
	tryID := "tr_try_lost_" + orgID
	// The pass made try 1 and named its payment; the claim's lease ran out a minute ago, and no webhook came.
	leaseEnd := time.Now().Add(-time.Minute)
	seedRenewalTries(t, db, orgID, 1, &leaseEnd, tryID)
	mock := &mockMollie{
		getPayment:      renewalTryPayment(orgID, tryID, "paid", 1, dueOn, "mdt_renewal_card", time.Now().Add(-2*time.Hour)),
		getSubscription: endedSubscription,
		createSubscriptionWithStartDate: func(ctx context.Context, customerID string, amountCents int64, iv, desc, webhookURL string, startDate billing.ChargeDate) (billing.MollieSchedule, error) {
			return billing.MollieSchedule{SubscriptionID: "sub_new", Status: "active", NextChargeOn: startDate, AmountCents: amountCents, Currency: "EUR"}, nil
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	missed := renewalRetryMetric(t, metrics.RenewalRetryWebhookMissed)
	now := time.Now()

	jobs.RetryRenewalCharges(ctx, db, mock, newTestPaymentProcessor(db), lostWebhookConfig(), now, time.Now)

	if mock.subCreateCount != 1 || len(mock.recurringPayments) != 0 {
		t.Fatalf("subscriptions started %d, tries made %d; want the paid try booked (one new subscription) and no new try",
			mock.subCreateCount, len(mock.recurringPayments))
	}
	ob := mustBillingRow(t, db, orgID)
	if ob.SubscriptionStatus != billingstate.StatusActive || ob.PaymentFailedAt != nil || billing.RenewalRetriesJoined(ob) ||
		ob.BillingSubscriptionID != "sub_new" || ob.LastPaymentID != tryID {
		t.Fatalf("status %q, failure %v, tries %d/%v/%q, subscription %q, last payment %q; want the plan restored by the try",
			ob.SubscriptionStatus, ob.PaymentFailedAt, ob.RenewalRetries, ob.RenewalRetryAt, ob.RenewalRetryPaymentID, ob.BillingSubscriptionID, ob.LastPaymentID)
	}
	if n := invoicesFor(t, db, tryID); n != 1 {
		t.Errorf("invoices for the try = %d, want 1", n)
	}
	if done, err := db.HasCompletedClaim(ctx, tryID); err != nil || !done {
		t.Errorf("claim completed = %v (%v), want true", done, err)
	}
	if got := renewalRetryMetric(t, metrics.RenewalRetryWebhookMissed) - missed; got != 1 {
		t.Errorf("webhook_missed counted %v, want 1", got)
	}

	// The webhook comes after all, twice.
	router := newWebhookRouter(db)
	for i := 0; i < 2; i++ {
		if w := postWebhook(router, tryID); w.Code != http.StatusOK {
			t.Fatalf("late webhook %d: code = %d (%s)", i+1, w.Code, w.Body.String())
		}
	}
	if mock.subCreateCount != 1 {
		t.Errorf("the late webhook started another subscription: %d", mock.subCreateCount)
	}
	if n := invoicesFor(t, db, tryID); n != 1 {
		t.Errorf("invoices for the try after the late webhook = %d, want 1", n)
	}
	if after := mustBillingRow(t, db, orgID); after.SubscriptionStatus != billingstate.StatusActive || after.BillingSubscriptionID != "sub_new" ||
		after.LastPaymentID != tryID || !after.NextChargeOn.Equal(ob.NextChargeOn) {
		t.Errorf("after the late webhook: status %q, subscription %q, last payment %q, next %s; want the row as the pass left it",
			after.SubscriptionStatus, after.BillingSubscriptionID, after.LastPaymentID, after.NextChargeOn)
	}

	jobs.RetryRenewalCharges(ctx, db, mock, newTestPaymentProcessor(db), lostWebhookConfig(), now.Add(time.Hour), time.Now)
	if mock.subCreateCount != 1 || len(mock.recurringPayments) != 0 {
		t.Errorf("a later pass: subscriptions started %d, tries made %d; want nothing more", mock.subCreateCount, len(mock.recurringPayments))
	}
	if n := paymentFailedNotices(t, db, orgID); n != 0 {
		t.Errorf("payment-failed notices = %d, want none", n)
	}
}

// TestBillingRenewalRetry_LostFailedWebhookFreesTheCheckout: a failed try's webhook never comes. While the row names the
// try, the card-change checkout asks no amount (it could still be paid); after the try's lease the pass reads it back,
// failed, and the webhook's own code schedules the next try a day after the failure and frees the checkout, which asks
// for the open amount again. The webhook arriving later changes nothing.
//
// MUTATION CHECK: leave the read-back out of the pass (screenRenewalRetry), and the try stays in flight: the checkout
// asks nothing until day 14.
func TestBillingRenewalRetry_LostFailedWebhookFreesTheCheckout(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	dueOn := billing.ChargeDateFromTime(time.Now().Add(-26 * time.Hour))
	seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, dueOn)
	markPastDue(t, db, orgID, 26*time.Hour)
	cleanNotices(t, db, orgID)
	tryID := "tr_try_lost_failed_" + orgID
	leaseEnd := time.Now().Add(-time.Minute)
	seedRenewalTries(t, db, orgID, 1, &leaseEnd, tryID)
	failedAt := time.Now().UTC().Truncate(time.Second).Add(-50 * time.Minute)
	mock := &mockMollie{
		getPayment:      renewalTryPayment(orgID, tryID, "failed", 1, dueOn, "mdt_renewal_card", failedAt),
		getSubscription: endedSubscription,
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	if w := postUpdatePaymentMethod(db, orgID); w.Code != http.StatusOK || mock.firstPaymentAmountCents != 0 {
		t.Fatalf("checkout while the try is in flight: code %d, asks %d cents; want a plain card change", w.Code, mock.firstPaymentAmountCents)
	}

	jobs.RetryRenewalCharges(ctx, db, mock, newTestPaymentProcessor(db), lostWebhookConfig(), time.Now(), time.Now)

	next := failedAt.Add(24 * time.Hour)
	ob := mustBillingRow(t, db, orgID)
	if ob.RenewalRetries != 1 || ob.RenewalRetryPaymentID != "" || ob.RenewalRetryAt == nil || !ob.RenewalRetryAt.Equal(next) ||
		ob.SubscriptionStatus != billingstate.StatusPastDue {
		t.Fatalf("tries %d, in flight %q, next %v, status %s; want 1 used, none in flight, the next a day after the failure (%s), still past due",
			ob.RenewalRetries, ob.RenewalRetryPaymentID, ob.RenewalRetryAt, ob.SubscriptionStatus, next)
	}
	if done, err := db.HasCompletedClaim(ctx, tryID); err != nil || !done {
		t.Errorf("claim completed = %v (%v), want true", done, err)
	}
	if len(mock.recurringPayments) != 0 {
		t.Errorf("a try was made at once: %d; the next is due a day after the failure", len(mock.recurringPayments))
	}
	if w := postUpdatePaymentMethod(db, orgID); w.Code != http.StatusOK || mock.firstPaymentAmountCents != 2420 ||
		mock.firstPaymentMetadata["type"] != billing.PaymentTypeDunningCure {
		t.Errorf("checkout after the failed try was applied: code %d, asks %d cents as %q; want the open 2420", w.Code,
			mock.firstPaymentAmountCents, mock.firstPaymentMetadata["type"])
	}

	if w := postWebhook(newWebhookRouter(db), tryID); w.Code != http.StatusOK {
		t.Fatalf("late webhook: code = %d (%s)", w.Code, w.Body.String())
	}
	if after := mustBillingRow(t, db, orgID); after.RenewalRetries != 1 || after.RenewalRetryAt == nil || !after.RenewalRetryAt.Equal(next) {
		t.Errorf("after the late webhook: tries %d, next %v; want them as the pass left them", after.RenewalRetries, after.RenewalRetryAt)
	}
	if n := paymentFailedNotices(t, db, orgID); n != 0 {
		t.Errorf("payment-failed notices = %d, want none: a try's failure tells nobody", n)
	}
}

// TestBillingRenewalRetry_ATryStillOpenAtMollieIsWaitedOn: after its lease, a try Mollie still holds pending (a direct
// debit) is not handed to the webhook's code: the pass reads it again an hour later, and the checkout stays a plain card
// change, since the try can still be paid.
func TestBillingRenewalRetry_ATryStillOpenAtMollieIsWaitedOn(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	dueOn := billing.ChargeDateFromTime(time.Now().Add(-26 * time.Hour))
	seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, dueOn)
	markPastDue(t, db, orgID, 26*time.Hour)
	tryID := "tr_try_pending_" + orgID
	leaseEnd := time.Now().Add(-time.Minute)
	seedRenewalTries(t, db, orgID, 1, &leaseEnd, tryID)
	pending := renewalTryPayment(orgID, tryID, "pending", 1, dueOn, "mdt_renewal_card", time.Now())
	mock := &mockMollie{getPayment: pending, getSubscription: endedSubscription}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	now := time.Now().UTC().Truncate(time.Second)

	jobs.RetryRenewalCharges(ctx, db, mock, newTestPaymentProcessor(db), lostWebhookConfig(), now, time.Now)

	ob := mustBillingRow(t, db, orgID)
	if ob.RenewalRetryPaymentID != tryID || ob.RenewalRetryAt == nil || !ob.RenewalRetryAt.Equal(now.Add(time.Hour)) || ob.SubscriptionStatus != billingstate.StatusPastDue {
		t.Fatalf("in flight %q, read again at %v, status %s; want the try kept in flight, read again at %s", ob.RenewalRetryPaymentID,
			ob.RenewalRetryAt, ob.SubscriptionStatus, now.Add(time.Hour))
	}
	if done, err := db.HasCompletedClaim(ctx, tryID); err != nil || done {
		t.Errorf("a claim was completed for an open try (%v, %v)", done, err)
	}
	if w := postUpdatePaymentMethod(db, orgID); w.Code != http.StatusOK || mock.firstPaymentAmountCents != 0 {
		t.Errorf("checkout while the try is pending at Mollie: code %d, asks %d cents; want a plain card change", w.Code, mock.firstPaymentAmountCents)
	}
}
