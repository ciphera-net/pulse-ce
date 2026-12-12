//go:build !community

package database

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/billingstate"
)

// The open amount and "Pay now" (migration 321), and Mollie's own retry of the failed renewal (migration 322). The first
// test needs no database; the rest are DB-backed (TEST_DATABASE_URL), named TestBillingPayNow* and TestBillingMollieRetry*,
// and selected by ci/selectors/test/integration/internal/database/billing-pay-now-321.txt and billing-mollie-retry-322.txt
// (and baseline's TestBilling).

// TestBillingPayNowResetWithEveryFailureEnd: a failure's open amount, its Pay now and Mollie's own retry of it end with
// the failure, so the reset every failure-ending statement carries (renewalRetryResetSet, held by
// TestEveryFailureEndResetsTheRenewalRetries) resets all five columns. TestBillingRenewalRetryEveryEndResetsIt runs every
// such statement against Postgres.
//
// MUTATION CHECK: drop payNowResetSet from renewalRetryResetSet, or a column from payNowResetSet, and this fails.
func TestBillingPayNowResetWithEveryFailureEnd(t *testing.T) {
	for _, col := range []string{"open_amount_cents = NULL", "open_amount_currency = ''", "pay_now_payment_id = ''", "pay_now_started_at = NULL",
		"mollie_retry_payment_id = ''"} {
		if !strings.Contains(renewalRetryResetSet, col) {
			t.Errorf("renewalRetryResetSet does not reset %q", col)
		}
	}
}

// seedPastDue puts a seeded row into a failed payment at failedAt.
func seedPastDue(t *testing.T, c *Client, orgID string, failedAt time.Time) {
	t.Helper()
	setBilling(t, c, orgID, "subscription_status = 'past_due', payment_failed_at = '"+failedAt.Format(time.RFC3339Nano)+"'")
}

// TestBillingPayNowClaimIsACompareAndSet: a Pay now's claim matches only a past-due team with the failure read, not
// cancelling, holding no Pay now at Mollie or claimed inside its lease and no try of the failed renewal at Mollie or
// claimed, and only once; the record, the release and the end each match only the claim or payment they were given.
func TestBillingPayNowClaimIsACompareAndSet(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	failedAt := now.Add(-26 * time.Hour)
	next := billingstate.ChargeDateFromTime(now.Add(-26 * time.Hour))
	claim := func(orgID string, at time.Time) PayNowClaim {
		return PayNowClaim{OrgID: orgID, FailedAt: failedAt, Now: at, StaleBefore: at.Add(-time.Hour)}
	}

	orgID := uniqueOrgID(t)
	seedBilling(t, c, orgID, "business", billingstate.StatusActive, 100000, next)
	seedPastDue(t, c, orgID, failedAt)

	if ok, err := c.ClaimPayNow(ctx, claim(orgID, now)); err != nil || !ok {
		t.Fatalf("first claim = %v (%v), want claimed", ok, err)
	}
	ob := mustGetBilling(t, c, orgID)
	if ob.PayNowStartedAt == nil || !ob.PayNowStartedAt.Equal(now) || ob.PayNowPaymentID != "" {
		t.Fatalf("after the claim: started %v, payment %q; want %s and none", ob.PayNowStartedAt, ob.PayNowPaymentID, now)
	}
	if ok, err := c.ClaimPayNow(ctx, claim(orgID, now.Add(time.Second))); err != nil || ok {
		t.Fatalf("a second claim inside the lease = %v (%v), want refused", ok, err)
	}
	if ok, err := c.RecordPayNowPayment(ctx, orgID, now.Add(time.Second), "tr_other"); err != nil || ok {
		t.Fatalf("a record for another claim = %v (%v), want refused", ok, err)
	}
	if ok, err := c.RecordPayNowPayment(ctx, orgID, now, "tr_paynow"); err != nil || !ok {
		t.Fatalf("record = %v (%v), want recorded", ok, err)
	}
	if ok, err := c.RecordPayNowPayment(ctx, orgID, now, "tr_again"); err != nil || ok {
		t.Fatalf("a second record = %v (%v), want refused", ok, err)
	}
	if ok, err := c.ReleasePayNow(ctx, orgID, now); err != nil || ok {
		t.Fatalf("a release of a claim whose payment is named = %v (%v), want refused", ok, err)
	}
	// A payment named holds a new claim back however old it is.
	if ok, err := c.ClaimPayNow(ctx, claim(orgID, now.Add(3*time.Hour))); err != nil || ok {
		t.Fatalf("a claim over a payment named = %v (%v), want refused", ok, err)
	}
	if ok, err := c.EndPayNow(ctx, orgID, "tr_other"); err != nil || ok {
		t.Fatalf("ending another payment = %v (%v), want refused", ok, err)
	}
	if ok, err := c.EndPayNow(ctx, orgID, "tr_paynow"); err != nil || !ok {
		t.Fatalf("end = %v (%v), want ended", ok, err)
	}
	if ob := mustGetBilling(t, c, orgID); ob.PayNowStartedAt != nil || ob.PayNowPaymentID != "" {
		t.Fatalf("after the end: started %v, payment %q; want none", ob.PayNowStartedAt, ob.PayNowPaymentID)
	}
	if ok, err := c.EndPayNow(ctx, orgID, "tr_paynow"); err != nil || ok {
		t.Fatalf("a second end = %v (%v), want refused", ok, err)
	}

	// A claim Mollie created nothing for is given back once.
	later := now.Add(time.Minute)
	if ok, err := c.ClaimPayNow(ctx, claim(orgID, later)); err != nil || !ok {
		t.Fatalf("claim after the end = %v (%v), want claimed", ok, err)
	}
	if ok, err := c.ReleasePayNow(ctx, orgID, later); err != nil || !ok {
		t.Fatalf("release = %v (%v), want released", ok, err)
	}
	if ok, err := c.ReleasePayNow(ctx, orgID, later); err != nil || ok {
		t.Fatalf("a second release = %v (%v), want refused", ok, err)
	}

	// A claim with no payment named holds for its lease only.
	stale := now.Add(-2 * time.Hour)
	setBilling(t, c, orgID, "pay_now_started_at = '"+stale.Format(time.RFC3339Nano)+"', pay_now_payment_id = ''")
	if ok, err := c.ClaimPayNow(ctx, claim(orgID, now)); err != nil || !ok {
		t.Fatalf("a claim over one whose lease is over = %v (%v), want claimed", ok, err)
	}

	for _, tc := range []struct{ name, set string }{
		{"not past due", "subscription_status = 'active'"},
		{"another failure", "payment_failed_at = NOW() - interval '3 days'"},
		{"no failure", "payment_failed_at = NULL"},
		{"cancelling", "cancel_at_period_end = TRUE"},
		{"a try at Mollie", "renewal_retries = 1, renewal_retry_payment_id = 'tr_try'"},
		{"a try claimed", "renewal_retries = 1, renewal_retry_at = NOW() + interval '1 hour', renewal_retry_claimed_at = NOW()"},
		{"a try claimed after its lease", "renewal_retries = 1, renewal_retry_at = NOW() - interval '1 hour', renewal_retry_claimed_at = NOW() - interval '2 hours'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := uniqueOrgID(t)
			seedBilling(t, c, o, "business", billingstate.StatusActive, 100000, next)
			seedPastDue(t, c, o, failedAt)
			setBilling(t, c, o, tc.set)
			if ok, err := c.ClaimPayNow(ctx, claim(o, now)); err != nil || ok {
				t.Errorf("claim = %v (%v), want refused", ok, err)
			}
		})
	}
}

// TestBillingPayNowHoldsTheRenewalTry: the billing pass's claim of a try does not match while a Pay now of the team is
// at Mollie (its payment named) or claimed inside its lease; a claim after its lease no longer holds it.
//
// MUTATION CHECK: drop the pay_now conditions from ClaimRenewalRetry, and the first two cases claim.
func TestBillingPayNowHoldsTheRenewalTry(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	due := now.Add(-time.Hour)
	failedAt := now.Add(-25 * time.Hour)
	next := billingstate.ChargeDateFromTime(failedAt)
	for _, tc := range []struct {
		name  string
		set   string
		claim bool
	}{
		{"a Pay now at Mollie", "pay_now_started_at = NOW() - interval '3 hours', pay_now_payment_id = 'tr_paynow'", false},
		{"a Pay now claimed inside its lease", "pay_now_started_at = NOW() - interval '5 minutes'", false},
		{"a Pay now claimed after its lease", "pay_now_started_at = NOW() - interval '2 hours'", true},
		{"no Pay now", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := uniqueOrgID(t)
			seedBilling(t, c, o, "business", billingstate.StatusActive, 100000, next)
			seedRenewalFailure(t, c, o, failedAt, 0, &due, "")
			if tc.set != "" {
				setBilling(t, c, o, tc.set)
			}
			claim := renewalClaim(o, 0, now)
			claim.PayNowStaleBefore = now.Add(-time.Hour)
			if ok, err := c.ClaimRenewalRetry(ctx, claim); err != nil || ok != tc.claim {
				t.Errorf("claim = %v (%v), want %v", ok, err, tc.claim)
			}
		})
	}
	// The zero time lets no Pay now claim through at all.
	o := uniqueOrgID(t)
	seedBilling(t, c, o, "business", billingstate.StatusActive, 100000, next)
	seedRenewalFailure(t, c, o, failedAt, 0, &due, "")
	setBilling(t, c, o, "pay_now_started_at = NOW() - interval '2 days'")
	if ok, err := c.ClaimRenewalRetry(ctx, renewalClaim(o, 0, now)); err != nil || ok {
		t.Errorf("claim with no PayNowStaleBefore over an old Pay now claim = %v (%v), want refused", ok, err)
	}
}

// TestBillingPayNowOpenAmount: the open amount is stored once per failure while none is known (the payment webhook, the
// reconciler), corrected only by a Pay now for the failure it read, and only for a past-due team.
func TestBillingPayNowOpenAmount(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	failedAt := now.Add(-2 * time.Hour)
	next := billingstate.ChargeDateFromTime(now)
	amount := func(o string) (int64, string) {
		ob := mustGetBilling(t, c, o)
		if ob.OpenAmountCents == nil {
			return 0, ob.OpenAmountCurrency
		}
		return *ob.OpenAmountCents, ob.OpenAmountCurrency
	}

	orgID := uniqueOrgID(t)
	seedBilling(t, c, orgID, "business", billingstate.StatusActive, 100000, next)
	if ok, err := c.SetOpenAmountIfUnknown(ctx, orgID, 2420, "EUR"); err != nil || ok {
		t.Fatalf("set on an active team = %v (%v), want refused", ok, err)
	}
	seedPastDue(t, c, orgID, failedAt)
	if ok, err := c.SetOpenAmountIfUnknown(ctx, orgID, 2420, "EUR"); err != nil || !ok {
		t.Fatalf("set = %v (%v), want set", ok, err)
	}
	if cents, cur := amount(orgID); cents != 2420 || cur != "EUR" {
		t.Fatalf("open amount %d %q, want 2420 EUR", cents, cur)
	}
	if ok, err := c.SetOpenAmountIfUnknown(ctx, orgID, 1210, "EUR"); err != nil || ok {
		t.Fatalf("a second set = %v (%v), want refused: the first is kept", ok, err)
	}
	if _, err := c.SetOpenAmountIfUnknown(ctx, orgID, 0, "EUR"); err == nil {
		t.Fatal("set of no amount: want an error")
	}
	if ok, err := c.RefreshOpenAmount(ctx, orgID, failedAt, 2420, "EUR"); err != nil || ok {
		t.Fatalf("refresh to the same amount = %v (%v), want nothing changed", ok, err)
	}
	if ok, err := c.RefreshOpenAmount(ctx, orgID, failedAt.Add(-time.Hour), 1815, "EUR"); err != nil || ok {
		t.Fatalf("refresh for another failure = %v (%v), want refused", ok, err)
	}
	if ok, err := c.RefreshOpenAmount(ctx, orgID, failedAt, 1815, "EUR"); err != nil || !ok {
		t.Fatalf("refresh = %v (%v), want changed", ok, err)
	}
	if cents, _ := amount(orgID); cents != 1815 {
		t.Fatalf("open amount %d, want 1815", cents)
	}
	// The failure's end forgets it.
	if err := c.ClearPaymentFailedAt(ctx, orgID); err != nil {
		t.Fatal(err)
	}
	if cents, cur := amount(orgID); cents != 0 || cur != "" {
		t.Fatalf("after the failure ended: %d %q, want none", cents, cur)
	}
}

// TestBillingPayNowListToReadBack: the billing pass reads back only a Pay now whose payment is named and which started
// before the cutoff, oldest first.
func TestBillingPayNowListToReadBack(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC()
	next := billingstate.ChargeDateFromTime(now)
	seed := func(set string) string {
		o := uniqueOrgID(t)
		seedBilling(t, c, o, "business", billingstate.StatusActive, 100000, next)
		seedPastDue(t, c, o, now.Add(-2*24*time.Hour))
		if set != "" {
			setBilling(t, c, o, set)
		}
		return o
	}
	older := seed("pay_now_started_at = NOW() - interval '3 hours', pay_now_payment_id = 'tr_old'")
	old := seed("pay_now_started_at = NOW() - interval '2 hours', pay_now_payment_id = 'tr_mid'")
	seeded := map[string]bool{older: true, old: true}
	seeded[seed("pay_now_started_at = NOW() - interval '10 minutes', pay_now_payment_id = 'tr_new'")] = true
	seeded[seed("pay_now_started_at = NOW() - interval '3 hours'")] = true
	seeded[seed("")] = true

	got, err := c.ListPayNowsToReadBack(ctx, now.Add(-time.Hour), 1000)
	if err != nil {
		t.Fatal(err)
	}
	var mine []PayNowToReadBack
	for _, p := range got {
		if seeded[p.OrgID] {
			mine = append(mine, p)
		}
	}
	if len(mine) != 2 || mine[0].OrgID != older || mine[0].PaymentID != "tr_old" || mine[1].OrgID != old || mine[1].PaymentID != "tr_mid" {
		t.Fatalf("listed %v, want the two named before the cutoff, oldest first", mine)
	}
}

// TestBillingMollieRetryRecordAndEnd: the record of Mollie's own retry of the failed renewal (migration 322) is a
// compare-and-set on the failure read (only a past-due team at that failure, and only a change), its end only forgets the
// payment it is given, and the failure's apply forgets the failed payment in its own transaction: Mollie's retry that
// failed or expired is no longer shown as being processed, another payment's failure leaves the record alone.
//
// MUTATION CHECK: drop "AND payment_failed_at = $2" from RecordMollieRetryPayment, and "another failure" records; drop
// endMollieRetryPaymentTx from ApplyPaymentFailure, and the failed retry stays recorded; let EndMollieRetryPayment match
// any payment, and "another payment's end" forgets it.
func TestBillingMollieRetryRecordAndEnd(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	failedAt := now.Add(-26 * time.Hour)
	next := billingstate.ChargeDateFromTime(failedAt)

	orgID := uniqueOrgID(t)
	seedBilling(t, c, orgID, "business", billingstate.StatusActive, 100000, next)
	if ok, err := c.RecordMollieRetryPayment(ctx, orgID, failedAt, "tr_retry"); err != nil || ok {
		t.Fatalf("recorded for an active team = %v (%v), want refused", ok, err)
	}
	seedPastDue(t, c, orgID, failedAt)
	if ok, err := c.RecordMollieRetryPayment(ctx, orgID, failedAt.Add(-time.Hour), "tr_retry"); err != nil || ok {
		t.Fatalf("recorded for another failure = %v (%v), want refused", ok, err)
	}
	if ok, err := c.RecordMollieRetryPayment(ctx, orgID, failedAt, "tr_retry"); err != nil || !ok {
		t.Fatalf("record = %v (%v), want recorded", ok, err)
	}
	if ob := mustGetBilling(t, c, orgID); ob.MollieRetryPaymentID != "tr_retry" {
		t.Fatalf("recorded %q, want tr_retry", ob.MollieRetryPaymentID)
	}
	if ok, err := c.RecordMollieRetryPayment(ctx, orgID, failedAt, "tr_retry"); err != nil || ok {
		t.Fatalf("the same record again = %v (%v), want no change", ok, err)
	}
	if _, err := c.RecordMollieRetryPayment(ctx, orgID, failedAt, ""); err == nil {
		t.Error("an empty payment id recorded without an error")
	}
	if ok, err := c.EndMollieRetryPayment(ctx, orgID, "tr_other"); err != nil || ok {
		t.Fatalf("another payment's end = %v (%v), want refused", ok, err)
	}
	if ok, err := c.EndMollieRetryPayment(ctx, orgID, "tr_retry"); err != nil || !ok {
		t.Fatalf("end = %v (%v), want ended", ok, err)
	}
	if ok, err := c.EndMollieRetryPayment(ctx, orgID, "tr_retry"); err != nil || ok {
		t.Fatalf("a second end = %v (%v), want no change", ok, err)
	}

	// The failure's apply forgets the failed payment, in the claim's transaction; another payment's failure does not.
	if ok, err := c.RecordMollieRetryPayment(ctx, orgID, failedAt, "tr_retry_2"); err != nil || !ok {
		t.Fatalf("record again = %v (%v)", ok, err)
	}
	for _, id := range []string{"tr_other_failure", "tr_retry_2"} {
		if _, err := c.ClaimWebhookEvent(ctx, id, billingstate.EventFailure, orgID); err != nil {
			t.Fatalf("claim %s: %v", id, err)
		}
	}
	if err := c.ApplyPaymentFailure(ctx, orgID, now, "tr_other_failure", billingstate.EventFailure); err != nil {
		t.Fatalf("apply another failure: %v", err)
	}
	if ob := mustGetBilling(t, c, orgID); ob.MollieRetryPaymentID != "tr_retry_2" {
		t.Fatalf("after another payment's failure: %q, want tr_retry_2 kept", ob.MollieRetryPaymentID)
	}
	if err := c.ApplyPaymentFailure(ctx, orgID, now, "tr_retry_2", billingstate.EventFailure); err != nil {
		t.Fatalf("apply the retry's failure: %v", err)
	}
	ob := mustGetBilling(t, c, orgID)
	if ob.MollieRetryPaymentID != "" {
		t.Errorf("after the retry's failure: %q, want forgotten", ob.MollieRetryPaymentID)
	}
	if ob.PaymentFailedAt == nil || !ob.PaymentFailedAt.Equal(failedAt) || ob.SubscriptionStatus != billingstate.StatusPastDue {
		t.Errorf("failure %v, status %q; want the first failure kept, past due", ob.PaymentFailedAt, ob.SubscriptionStatus)
	}
	if done, err := c.HasCompletedClaim(ctx, "tr_retry_2"); err != nil || !done {
		t.Errorf("the retry's claim completed = %v (%v), want true", done, err)
	}
}
