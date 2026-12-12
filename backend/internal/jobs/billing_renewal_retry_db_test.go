//go:build !community

package jobs

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
)

// The renewal tries against the real SQL (TEST_DATABASE_URL; selected in CI by
// ci/selectors/test/integration/internal/jobs/billing-renewal-retries.txt): the reconciler lets an already past-due team
// join, and the billing pass makes its try once. Mollie is the reconciler's reconcileMollie (billing_reconciler_test.go)
// and the pass's renewalMollie (billing_renewal_retry_test.go).

func renewalRetryTestDB(t *testing.T) *database.Client {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping the renewal retry integration test")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return database.NewClientFromDB(db)
}

var renewalRetryOrgCounter int

// seedPastDueTeam inserts a team on Business 100,000 monthly whose renewal was declined at failedAt and whose
// subscription (its own id) Mollie has since ended: past due, no next charge date (the reconciler cleared it), no tries
// yet. Returns its org id, Mollie customer id and subscription id.
func seedPastDueTeam(t *testing.T, db *database.Client, failedAt time.Time) (string, string, string) {
	t.Helper()
	ctx := context.Background()
	renewalRetryOrgCounter++
	orgID := fmt.Sprintf("00000000-0000-4000-d000-%012x", renewalRetryOrgCounter)
	customerID, subID := "cst_rr_"+orgID[len(orgID)-6:], "sub_rr_"+orgID[len(orgID)-6:]
	if _, err := db.GetDB().ExecContext(ctx, `
		INSERT INTO organization_billing
			(organization_id, billing_customer_id, billing_subscription_id, billing_mandate_id, plan_id, billing_interval,
			 pageview_limit, subscription_status, billing_country, payment_failed_at, created_at, updated_at)
		VALUES ($1, $2, $3, 'mdt_pinned', 'business', 'month', 100000, 'past_due', 'BE', $4, NOW(), NOW())`,
		orgID, customerID, subID, failedAt); err != nil {
		t.Fatalf("seed: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.GetDB().ExecContext(ctx, `DELETE FROM organization_billing WHERE organization_id = $1`, orgID)
	})
	return orgID, customerID, subID
}

// TestBillingRenewalRetryReconcilerJoinsAndThePassTriesOnce: a team declined a day and a half before the tries shipped,
// its subscription ended at Mollie, joins on the reconciler's pass for the four tries left, without a manual step, and
// only once; the billing pass then makes its try once, claimed and recorded in SQL (the claim closed by the record), on
// the card the renewal was declined on and never on the customer's other card.
func TestBillingRenewalRetryReconcilerJoinsAndThePassTriesOnce(t *testing.T) {
	db := renewalRetryTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	failedAt := now.Add(-31 * time.Hour)
	orgID, customerID, subID := seedPastDueTeam(t, db, failedAt)

	billing.SetMollieClientForTest(&reconcileMollie{schedules: map[string]billing.MollieSchedule{
		subID: {SubscriptionID: subID, Status: "canceled", AmountCents: 1500, Currency: "EUR"},
	}})
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	w := reconcileWorker(t, db)
	w.reconcileProvider(ctx, now)

	ob := mustRow(t, db, orgID)
	if ob.RenewalRetries != 1 || ob.RenewalRetryAt == nil || !ob.RenewalRetryAt.Equal(now) || ob.RenewalRetryPaymentID != "" {
		t.Fatalf("after the reconciler: tries %d, next %v, in flight %q; want one day counted and the next try due now (%s)",
			ob.RenewalRetries, ob.RenewalRetryAt, ob.RenewalRetryPaymentID, now)
	}
	w.reconcileProvider(ctx, now.Add(time.Hour))
	if ob := mustRow(t, db, orgID); ob.RenewalRetries != 1 || ob.RenewalRetryAt == nil || !ob.RenewalRetryAt.Equal(now) {
		t.Fatalf("a second reconciler pass joined again: %d, %v", ob.RenewalRetries, ob.RenewalRetryAt)
	}

	var log []string
	m := &renewalMollie{
		log:   &log,
		sched: billing.MollieSchedule{Status: "canceled", AmountCents: 1500, Currency: "EUR"},
		payments: []billing.MolliePaymentSummary{{ID: "tr_renewal_" + orgID, Status: "failed", SubscriptionID: subID,
			MandateID: "mdt_pinned", Method: "creditcard", CreatedAt: failedAt.Add(-4 * time.Second)}},
		mandates: map[string]billing.MollieMandate{"mdt_pinned": validCard("mdt_pinned"), "mdt_card": validCard("mdt_card")},
	}
	cfg := &config.Config{PulseAppURL: "https://pulse.test"}
	webhook := &renewalWebhook{store: newRenewalStore(&log), claimed: map[string]bool{}}
	for _, at := range []time.Time{now.Add(time.Minute), now.Add(30 * time.Minute), now.Add(3 * time.Hour)} {
		RetryRenewalCharges(ctx, db, m, webhook, cfg, at, func() time.Time { return at })
	}
	tries := 0
	for _, c := range m.charges {
		if c.customerID == customerID {
			tries++
			if c.mandateID != "mdt_pinned" || c.amountCents != 1500 || c.metadata["try"] != "2" || c.metadata["org_id"] != orgID ||
				c.metadata["type"] != billing.PaymentTypeRenewalRetry {
				t.Errorf("try = %+v, want try 2 of the open 1500 on mdt_pinned", c)
			}
		}
	}
	if tries != 1 {
		t.Fatalf("tries = %d, want 1 (log %v)", tries, log)
	}
	ob = mustRow(t, db, orgID)
	// The pass three hours on found the try past its lease and read it back: Mollie holds it open (the fake's pending), so
	// it is read again an hour later, and nothing was handed to the webhook's code.
	readAgain := now.Add(3 * time.Hour).Add(renewalRetryLookAgain)
	if ob.RenewalRetries != 2 || ob.RenewalRetryAt == nil || !ob.RenewalRetryAt.Equal(readAgain) || ob.RenewalRetryPaymentID != "tr_try_1" ||
		ob.RenewalRetryClaimedAt != nil || ob.SubscriptionStatus != billingstate.StatusPastDue {
		t.Errorf("after the try: tries %d, next %v, in flight %q, claimed %v, status %s; want 2, read back again at %s, the try recorded, the claim closed, still past due",
			ob.RenewalRetries, ob.RenewalRetryAt, ob.RenewalRetryPaymentID, ob.RenewalRetryClaimedAt, ob.SubscriptionStatus, readAgain)
	}
	if strings.Join(m.paymentReads, " ") != "tr_try_1" || len(webhook.handed) != 0 {
		t.Errorf("payments read back %v, handed to the webhook's code %v; want tr_try_1 read once, after its lease, and nothing handed over while it is open",
			m.paymentReads, webhook.handed)
	}
}

// TestBillingRenewalRetryReconcilerLeavesALiveSubscriptionToMollie: a past-due team whose subscription Mollie still
// holds live (it retries the renewal itself) does not join, whatever the reconciler reads.
func TestBillingRenewalRetryReconcilerLeavesALiveSubscriptionToMollie(t *testing.T) {
	db := renewalRetryTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	orgID, _, subID := seedPastDueTeam(t, db, now.Add(-2*time.Hour))
	billing.SetMollieClientForTest(&reconcileMollie{schedules: map[string]billing.MollieSchedule{
		subID: {SubscriptionID: subID, Status: "active", AmountCents: 1500, Currency: "EUR", NextChargeOn: billing.ChargeDateFromTime(now.Add(24 * time.Hour))},
	}})
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	reconcileWorker(t, db).reconcileProvider(ctx, now)
	if ob := mustRow(t, db, orgID); billing.RenewalRetriesJoined(ob) {
		t.Errorf("joined while Mollie's subscription is live: %d, %v", ob.RenewalRetries, ob.RenewalRetryAt)
	}
}

// TestBillingReconcilerRecordsMollieRetry: the reconciler keeps a past-due team's record of Mollie's own retry of its
// failed renewal (migration 322) true to Mollie's list against the real SQL: a retry Mollie holds pending is recorded on
// the reconciler's pass, without a press of Pay now, so the Billing page says a payment is being processed; once Mollie
// lists it failed (its webhook lost), the next pass forgets it. A live subscription is read, and the team does not join
// Pulse's tries.
//
// MUTATION CHECK: skip reconcileMollieRetry in reconcileProvider, and the retry is never recorded.
func TestBillingReconcilerRecordsMollieRetry(t *testing.T) {
	db := renewalRetryTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	failedAt := now.Add(-30 * time.Hour)
	orgID, customerID, subID := seedPastDueTeam(t, db, failedAt)
	retry := billing.MolliePaymentSummary{ID: "tr_mollie_retry_" + orgID, Status: "pending", SubscriptionID: subID,
		MandateID: "mdt_pinned", Method: "directdebit", CreatedAt: failedAt.Add(20 * time.Hour), Metadata: map[string]string{}}
	mollie := &reconcileMollie{
		schedules: map[string]billing.MollieSchedule{subID: {SubscriptionID: subID, Status: "active", AmountCents: 1500, Currency: "EUR",
			NextChargeOn: billing.ChargeDateFromTime(now.Add(29 * 24 * time.Hour))}},
		payments: map[string][]billing.MolliePaymentSummary{customerID: {retry}},
	}
	billing.SetMollieClientForTest(mollie)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	reconcileWorker(t, db).reconcileProvider(ctx, now)
	ob := mustRow(t, db, orgID)
	if ob.MollieRetryPaymentID != retry.ID {
		t.Fatalf("after the pass: recorded %q, want %s", ob.MollieRetryPaymentID, retry.ID)
	}
	if !billing.PaymentProcessing(ob) || billing.RenewalRetriesJoined(ob) {
		t.Errorf("processing %v, joined the tries %v; want a payment being processed and no try while the subscription is live",
			billing.PaymentProcessing(ob), billing.RenewalRetriesJoined(ob))
	}

	retry.Status = "failed"
	mollie.payments[customerID] = []billing.MolliePaymentSummary{retry}
	reconcileWorker(t, db).reconcileProvider(ctx, now.Add(time.Hour))
	if ob := mustRow(t, db, orgID); ob.MollieRetryPaymentID != "" || billing.PaymentProcessing(ob) {
		t.Errorf("after Mollie listed it failed: recorded %q, processing %v; want forgotten", ob.MollieRetryPaymentID, billing.PaymentProcessing(ob))
	}
}

// TestBillingRenewalRetryTakeoverThroughTheReconciler: against the real SQL, a team whose direct-debit renewal failed 49
// hours ago while Mollie's subscription stayed active, with no newer charge at Mollie, is taken over on the reconciler's
// pass (migration 330): the subscription cancelled once, the takeover recorded, the team on the tries with none used and
// the first due at once, its failure kept. The next pass reads the subscription Pulse ended and changes nothing, nor
// cancels again. The day-14 move to the free plan still counts from the failure, and ends the takeover with the tries.
func TestBillingRenewalRetryTakeoverThroughTheReconciler(t *testing.T) {
	db := renewalRetryTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	failedAt := now.Add(-49 * time.Hour)
	orgID, customerID, subID := seedPastDueTeam(t, db, failedAt)
	renewal := billing.MolliePaymentSummary{ID: "tr_renewal_" + orgID, Status: "failed", SubscriptionID: subID, MandateID: "mdt_pinned",
		Method: "directdebit", CreatedAt: failedAt.Add(-4 * time.Second), Metadata: map[string]string{}}
	m := &reconcileMollie{
		schedules: map[string]billing.MollieSchedule{subID: {SubscriptionID: subID, Status: "active", AmountCents: 1500, Currency: "EUR",
			NextChargeOn: billing.ChargeDateFromTime(now.Add(29 * 24 * time.Hour))}},
		payments: map[string][]billing.MolliePaymentSummary{customerID: {renewal}},
	}
	billing.SetMollieClientForTest(m)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	reconcileWorker(t, db).reconcileProvider(ctx, now)
	if len(m.cancelled) != 1 || m.cancelled[0] != subID {
		t.Fatalf("cancelled %v, want %s once", m.cancelled, subID)
	}
	ob := mustRow(t, db, orgID)
	if ob.RenewalTakeoverAt == nil || !ob.RenewalTakeoverAt.Equal(now) || ob.RenewalRetries != 0 || ob.RenewalRetryAt == nil || !ob.RenewalRetryAt.Equal(now) {
		t.Fatalf("after the pass: takeover %v, tries %d, due %v; want taken over at %v, none used, the first at once",
			ob.RenewalTakeoverAt, ob.RenewalRetries, ob.RenewalRetryAt, now)
	}
	if ob.PaymentFailedAt == nil || !ob.PaymentFailedAt.Equal(failedAt) || ob.SubscriptionStatus != billingstate.StatusPastDue {
		t.Errorf("failure %v, status %s; want the failure kept at %v, past due", ob.PaymentFailedAt, ob.SubscriptionStatus, failedAt)
	}

	m.schedules[subID] = billing.MollieSchedule{SubscriptionID: subID, Status: "canceled", AmountCents: 1500, Currency: "EUR"}
	reconcileWorker(t, db).reconcileProvider(ctx, now.Add(time.Hour))
	if len(m.cancelled) != 1 {
		t.Errorf("cancelled %v after the next pass, want once", m.cancelled)
	}
	if after := mustRow(t, db, orgID); after.RenewalRetries != 0 || after.RenewalRetryAt == nil || !after.RenewalRetryAt.Equal(now) ||
		after.RenewalTakeoverAt == nil || !after.RenewalTakeoverAt.Equal(now) {
		t.Errorf("the next pass changed the tries: %d, due %v, takeover %v", after.RenewalRetries, after.RenewalRetryAt, after.RenewalTakeoverAt)
	}

	free := database.FreeEntitlements{PlanID: "free", PageviewLimit: 10000}
	if ids, err := db.ExpireDunning(ctx, failedAt.Add(-time.Second), free); err != nil || slices.Contains(ids, orgID) {
		t.Fatalf("a second before day 14: moved %v (%v); want the team kept on its plan", ids, err)
	}
	if ids, err := db.ExpireDunning(ctx, failedAt, free); err != nil || !slices.Contains(ids, orgID) {
		t.Fatalf("on day 14: moved %v (%v); want the team moved to the free plan", ids, err)
	}
	if final := mustRow(t, db, orgID); final.RenewalTakeoverAt != nil || billing.RenewalRetriesJoined(final) {
		t.Errorf("after the move to the free plan: takeover %v, tries %d/%v; want both ended", final.RenewalTakeoverAt,
			final.RenewalRetries, final.RenewalRetryAt)
	}
}
