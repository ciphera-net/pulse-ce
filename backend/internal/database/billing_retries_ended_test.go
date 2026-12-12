//go:build !community

package database

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/billingstate"
)

// The records behind the retries-ended email and the card change's outcome (migration 331), against the real SQL. DB-backed
// (TEST_DATABASE_URL), named TestBillingRetriesEnded* and TestBillingCardChangeOutcome*, selected by
// ci/selectors/test/integration/internal/database/billing-retries-ended-331.txt (also matched by baseline's TestBilling).

// TestBillingRetriesEndedRenewal: the end of a renewal's tries is recorded once per failure and only where the email is
// owed: EndRenewalRetries with Notify writes it and never moves it, without Notify writes nothing, SkipRenewalRetries
// never writes it, and MarkRenewalRetriesOver writes it only for a past-due team with that failure, not cancelling,
// holding no tries and no end. The produced stamp is a compare-and-set on the end read; the list holds a team with an
// end and no stamp, and every upgrade end.
//
// MUTATION CHECK: drop the CASE from EndRenewalRetries' SET (always write), and the quiet end is recorded; drop
// "renewal_retries = 0" from MarkRenewalRetriesOver, and the team on the tries is marked; drop
// "renewal_retries_ended_notified_at IS NULL" from the list, and the notified team is listed.
func TestBillingRetriesEndedRenewal(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	failedAt := now.Add(-6 * 24 * time.Hour)
	next := billingstate.ChargeDateFromTime(now.Add(24 * 24 * time.Hour))
	due := now.Add(-time.Hour)
	newTeam := func(retries int, retryAt *time.Time) string {
		o := uniqueOrgID(t)
		seedBilling(t, c, o, "business", billingstate.StatusActive, 100000, next)
		seedRenewalFailure(t, c, o, failedAt, retries, retryAt, "")
		return o
	}

	t.Run("an end that tells", func(t *testing.T) {
		o := newTeam(4, &due)
		if ok, err := c.EndRenewalRetries(ctx, RenewalRetryEnd{OrgID: o, Retries: 4, MaxRetries: 5, Notify: true}); err != nil || !ok {
			t.Fatalf("end = %v (%v)", ok, err)
		}
		ob := mustGetBilling(t, c, o)
		if ob.RenewalRetriesEndedAt == nil || ob.RenewalRetriesEndedNotifiedAt != nil {
			t.Fatalf("ended at %v, notified %v; want the end recorded, no email yet", ob.RenewalRetriesEndedAt, ob.RenewalRetriesEndedNotifiedAt)
		}
		first := *ob.RenewalRetriesEndedAt
		// The row could only be ended again by a second set of tries; force one and end it: the moment never moves.
		setBilling(t, c, o, "renewal_retries = 2, renewal_retry_at = NOW()")
		if ok, err := c.EndRenewalRetries(ctx, RenewalRetryEnd{OrgID: o, Retries: 2, MaxRetries: 5, Notify: true}); err != nil || !ok {
			t.Fatalf("second end = %v (%v)", ok, err)
		}
		if got := mustGetBilling(t, c, o).RenewalRetriesEndedAt; got == nil || !got.Equal(first) {
			t.Errorf("ended at %v after a second end, want it kept at %v (the dedup key is built from it)", got, first)
		}
	})
	t.Run("an end that tells nobody", func(t *testing.T) {
		o := newTeam(1, &due)
		if ok, err := c.EndRenewalRetries(ctx, RenewalRetryEnd{OrgID: o, Retries: 1, MaxRetries: 5}); err != nil || !ok {
			t.Fatalf("end = %v (%v)", ok, err)
		}
		if got := mustGetBilling(t, c, o).RenewalRetriesEndedAt; got != nil {
			t.Errorf("ended at %v, want nothing recorded for a quiet end (cancelling, or a live subscription)", got)
		}
	})
	t.Run("a skip records no end", func(t *testing.T) {
		o := newTeam(0, nil)
		if ok, err := c.SkipRenewalRetries(ctx, RenewalRetrySkip{OrgID: o, FailedAt: failedAt, MaxRetries: 5}); err != nil || !ok {
			t.Fatalf("skip = %v (%v)", ok, err)
		}
		if got := mustGetBilling(t, c, o).RenewalRetriesEndedAt; got != nil {
			t.Errorf("ended at %v after a skip, want nothing: no try was ever promised", got)
		}
	})
	t.Run("Mollie gave up and no try was left", func(t *testing.T) {
		o := newTeam(0, nil)
		if ok, err := c.MarkRenewalRetriesOver(ctx, o, failedAt); err != nil || !ok {
			t.Fatalf("mark = %v (%v)", ok, err)
		}
		ob := mustGetBilling(t, c, o)
		if ob.RenewalRetriesEndedAt == nil || ob.RenewalRetries != 0 {
			t.Fatalf("ended at %v, tries %d; want the end recorded and no try counted", ob.RenewalRetriesEndedAt, ob.RenewalRetries)
		}
		if ok, err := c.MarkRenewalRetriesOver(ctx, o, failedAt); err != nil || ok {
			t.Errorf("a second mark = %v (%v), want refused: once per failure", ok, err)
		}
		for _, tc := range []struct{ name, set string }{
			{"not past due", "subscription_status = 'active'"},
			{"cancelling", "cancel_at_period_end = TRUE"},
			{"another failure", "payment_failed_at = NOW() - interval '1 day'"},
			{"on the tries", "renewal_retries = 2, renewal_retry_at = NOW()"},
			{"skipped", "renewal_retries = 5"},
			{"a try claimed", "renewal_retry_claimed_at = NOW()"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				o := newTeam(0, nil)
				setBilling(t, c, o, tc.set)
				if ok, err := c.MarkRenewalRetriesOver(ctx, o, failedAt); err != nil || ok {
					t.Errorf("mark = %v (%v), want refused", ok, err)
				}
			})
		}
	})
	t.Run("the produced stamp and the list", func(t *testing.T) {
		o := newTeam(0, nil)
		if ok, err := c.MarkRenewalRetriesOver(ctx, o, failedAt); err != nil || !ok {
			t.Fatalf("mark = %v (%v)", ok, err)
		}
		at := *mustGetBilling(t, c, o).RenewalRetriesEndedAt
		if !listed(t, c, o) {
			t.Fatal("a team with an end and no email is not listed")
		}
		if ok, err := c.MarkRenewalRetriesEndedNotified(ctx, o, at.Add(time.Second)); err != nil || ok {
			t.Errorf("a stamp for another end = %v (%v), want refused", ok, err)
		}
		if ok, err := c.MarkRenewalRetriesEndedNotified(ctx, o, at); err != nil || !ok {
			t.Fatalf("stamp = %v (%v)", ok, err)
		}
		if ok, err := c.MarkRenewalRetriesEndedNotified(ctx, o, at); err != nil || ok {
			t.Errorf("a second stamp = %v (%v), want refused", ok, err)
		}
		if listed(t, c, o) {
			t.Error("a team whose email was produced is still listed")
		}
	})
}

// listed reports whether the retries-ended list holds orgID.
func listed(t *testing.T, c *Client, orgID string) bool {
	t.Helper()
	ids, err := c.ListRetriesEndedNotices(context.Background(), 10000)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, id := range ids {
		if id == orgID {
			return true
		}
	}
	return false
}

// TestBillingRetriesEndedUpgrade: a failed upgrade charge keeps its amount while the retries run; a drop that tells
// records the end with the amount given, or with the one kept; a drop that tells nobody records nothing; the webhook's
// last failure records it for an active team that is not cancelling only; the clear is a compare-and-set.
//
// MUTATION CHECK: reset upgrade_failed_amount_cents before copying it (a separate statement), and the kept amount is
// lost; drop "subscription_status = $3" from ApplyProrationFailure's record, and the cancelled team is recorded.
func TestBillingRetriesEndedUpgrade(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	next := billingstate.ChargeDateFromTime(now.Add(20 * 24 * time.Hour))
	newTeam := func() string {
		o := uniqueOrgID(t)
		seedBilling(t, c, o, "business", billingstate.StatusActive, 100000, next)
		setBilling(t, c, o, "pending_plan_id = 'business', pending_limit = 250000, pending_interval = 'month', upgrade_retries = 1, "+
			"upgrade_payment_id = 'tr_up_1', billing_mandate_id = 'mdt_1'")
		return o
	}
	drop := func(o string, notify bool, amount int64) {
		t.Helper()
		if ok, err := c.DropPendingUpgrade(ctx, UpgradeDrop{OrgID: o, PlanID: "business", Limit: 250000, Interval: "month",
			Notify: notify, AmountCents: amount}); err != nil || !ok {
			t.Fatalf("drop = %v (%v)", ok, err)
		}
	}
	amountOf := func(ob *OrganizationBilling) int64 {
		if ob.UpgradeRetriesEndedAmountCents == nil {
			return -1
		}
		return *ob.UpgradeRetriesEndedAmountCents
	}

	t.Run("the kept amount names a drop", func(t *testing.T) {
		o := newTeam()
		if ok, err := c.ScheduleUpgradeRetry(ctx, UpgradeRetrySchedule{OrgID: o, Retries: 1, PaymentID: "tr_up_1",
			DueAt: now.Add(24 * time.Hour), FailedAmountCents: 1730}); err != nil || !ok {
			t.Fatalf("schedule = %v (%v)", ok, err)
		}
		drop(o, true, 0)
		ob := mustGetBilling(t, c, o)
		if ob.UpgradeRetriesEndedAt == nil || amountOf(ob) != 1730 || ob.PendingPlanID != "" {
			t.Fatalf("ended %v, amount %d, pending %q; want the drop recorded with the kept 1730 and the change gone",
				ob.UpgradeRetriesEndedAt, amountOf(ob), ob.PendingPlanID)
		}
		var kept *int64
		if err := c.getDB().QueryRowContext(ctx, `SELECT upgrade_failed_amount_cents FROM organization_billing WHERE organization_id = $1`, o).Scan(&kept); err != nil {
			t.Fatal(err)
		}
		if kept != nil {
			t.Errorf("the kept amount after the drop is %d, want reset with the retry state", *kept)
		}
		if ok, err := c.ClearUpgradeRetriesEnded(ctx, o, ob.UpgradeRetriesEndedAt.Add(time.Second)); err != nil || ok {
			t.Errorf("a clear of another drop = %v (%v), want refused", ok, err)
		}
		if ok, err := c.ClearUpgradeRetriesEnded(ctx, o, *ob.UpgradeRetriesEndedAt); err != nil || !ok {
			t.Fatalf("clear = %v (%v)", ok, err)
		}
		if ob := mustGetBilling(t, c, o); ob.UpgradeRetriesEndedAt != nil || ob.UpgradeRetriesEndedAmountCents != nil {
			t.Errorf("after the clear: %v, %v; want both gone", ob.UpgradeRetriesEndedAt, ob.UpgradeRetriesEndedAmountCents)
		}
	})
	t.Run("an amount given names it", func(t *testing.T) {
		o := newTeam()
		drop(o, true, 990)
		if ob := mustGetBilling(t, c, o); amountOf(ob) != 990 {
			t.Errorf("amount %d, want the 990 given", amountOf(ob))
		}
	})
	t.Run("a drop that tells nobody", func(t *testing.T) {
		o := newTeam()
		drop(o, false, 990)
		if ob := mustGetBilling(t, c, o); ob.UpgradeRetriesEndedAt != nil || ob.UpgradeRetriesEndedAmountCents != nil {
			t.Errorf("ended %v, amount %v; want nothing recorded", ob.UpgradeRetriesEndedAt, ob.UpgradeRetriesEndedAmountCents)
		}
	})
	t.Run("the webhook's last failure", func(t *testing.T) {
		for _, tc := range []struct {
			name, set string
			told      bool
		}{
			{"active", "", true},
			{"cancelling", "cancel_at_period_end = TRUE", false},
			{"not active", "subscription_status = 'canceled'", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				o := newTeam()
				if tc.set != "" {
					setBilling(t, c, o, tc.set)
				}
				id := "tr_up_last_" + o
				if _, err := c.ClaimWebhookEvent(ctx, id, billingstate.EventFailure, o); err != nil {
					t.Fatal(err)
				}
				if err := c.ApplyProrationFailure(ctx, o, id, billingstate.EventFailure, 2420); err != nil {
					t.Fatalf("apply: %v", err)
				}
				ob := mustGetBilling(t, c, o)
				if told := ob.UpgradeRetriesEndedAt != nil; told != tc.told || (tc.told && amountOf(ob) != 2420) {
					t.Errorf("ended %v, amount %d; want told=%v with 2420", ob.UpgradeRetriesEndedAt, amountOf(ob), tc.told)
				}
				if ob.PendingPlanID != "" {
					t.Errorf("pending %q, want the change cleared in every case", ob.PendingPlanID)
				}
			})
		}
	})
}

// TestBillingCardChangeOutcome: the cure records what the card change's checkout did in its own transaction, only when
// the payment it books is the team's latest update: restored for a team it cured, not_restored for one it could not;
// a payment that is not the update writes nothing; a new checkout clears it; the status read carries it.
//
// MUTATION CHECK: drop "payment_method_update_payment_id = $2" from the cure's write, and the Pay now case is recorded;
// drop the clear from RecordPaymentMethodUpdate, and the new checkout still reads restored.
func TestBillingCardChangeOutcome(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	next := billingstate.ChargeDateFromTime(now.Add(30 * 24 * time.Hour))
	cure := func(o, paymentID string) bool {
		t.Helper()
		if _, err := c.ClaimWebhookEvent(ctx, paymentID, billingstate.EventDunningCure, o); err != nil {
			t.Fatal(err)
		}
		applied, err := c.ApplyDunningCure(ctx, DunningCureInput{RenewalInput: RenewalInput{OrgID: o, CustomerID: "cst_seed",
			SubscriptionID: "sub_seed", NextChargeOn: next, LastPaymentAt: now, LastPaymentID: paymentID,
			Invoice: InvoiceMirrorInput{ProviderPaymentID: paymentID, AmountCents: 1240, VATCents: 260, TotalCents: 1500, Currency: "EUR",
				Status: "paid", DocumentType: "invoice", BillingCountry: "BE", OdooSyncStatus: billingstate.OdooPending},
			WebhookPaymentID: paymentID, WebhookEventType: billingstate.EventDunningCure}, MandateID: "mdt_new"})
		if err != nil {
			t.Fatalf("cure: %v", err)
		}
		return applied
	}
	outcome := func(o string) (string, bool) {
		t.Helper()
		u, err := c.GetPaymentMethodUpdate(ctx, o)
		if err != nil || u == nil {
			t.Fatalf("get update: %v %v", u, err)
		}
		return u.Outcome, u.Stored
	}
	newTeam := func(status string) string {
		o := uniqueOrgID(t)
		seedBilling(t, c, o, "business", status, 100000, next)
		if status == billingstate.StatusPastDue {
			setBilling(t, c, o, "payment_failed_at = NOW() - interval '3 days'")
		}
		return o
	}

	t.Run("restored", func(t *testing.T) {
		o := newTeam(billingstate.StatusPastDue)
		if err := c.RecordPaymentMethodUpdate(ctx, o, "tr_checkout_"+o); err != nil {
			t.Fatal(err)
		}
		if got, stored := outcome(o); got != "" || stored {
			t.Fatalf("before the webhook: %q stored=%v, want none", got, stored)
		}
		if !cure(o, "tr_checkout_"+o) {
			t.Fatal("the cure did not apply")
		}
		if got, stored := outcome(o); got != PaymentMethodUpdateRestored || !stored {
			t.Errorf("after the cure: %q stored=%v, want %q stored", got, stored, PaymentMethodUpdateRestored)
		}
		// A new checkout forgets what the last one did.
		if err := c.RecordPaymentMethodUpdate(ctx, o, "tr_checkout_2_"+o); err != nil {
			t.Fatal(err)
		}
		if got, _ := outcome(o); got != "" {
			t.Errorf("after a new checkout: %q, want none", got)
		}
	})
	t.Run("paid, nothing restored", func(t *testing.T) {
		o := newTeam(billingstate.StatusActive)
		if err := c.RecordPaymentMethodUpdate(ctx, o, "tr_checkout_"+o); err != nil {
			t.Fatal(err)
		}
		if cure(o, "tr_checkout_"+o) {
			t.Fatal("the cure applied to an active team")
		}
		if got, _ := outcome(o); got != PaymentMethodUpdateNotRestored {
			t.Errorf("after the cure: %q, want %q", got, PaymentMethodUpdateNotRestored)
		}
	})
	t.Run("a payment that is not the update", func(t *testing.T) {
		o := newTeam(billingstate.StatusPastDue)
		if err := c.RecordPaymentMethodUpdate(ctx, o, "tr_checkout_"+o); err != nil {
			t.Fatal(err)
		}
		if !cure(o, "tr_paynow_"+o) {
			t.Fatal("the cure did not apply")
		}
		if got, _ := outcome(o); got != "" {
			t.Errorf("after a Pay now's cure: %q, want none on the checkout", got)
		}
	})
}

// TestBillingUsageAnchorRenewal: a renewal booked with an anchor counts the meter from it (written after last_payment_at,
// whose write clears it), one without leaves the meter on the payment, and a renewal on a replacement subscription stores
// it.
//
// MUTATION CHECK: write the anchor before advanceScheduleTx in ApplyRenewal, and the anchor is cleared; drop the
// NewSubscription write, and the row keeps the subscription Mollie charged.
func TestBillingUsageAnchorRenewal(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	next := billingstate.ChargeDateFromTime(now.Add(30 * 24 * time.Hour))
	renew := func(o string, anchor *time.Time, sub string, replaced bool) {
		t.Helper()
		id := "tr_ren_" + o
		if _, err := c.ClaimWebhookEvent(ctx, id, billingstate.EventRenewal, o); err != nil {
			t.Fatal(err)
		}
		if err := c.ApplyRenewal(ctx, RenewalInput{OrgID: o, CustomerID: "cst_seed", SubscriptionID: sub, NextChargeOn: next,
			LastPaymentAt: now, LastPaymentID: id, WebhookPaymentID: id, WebhookEventType: billingstate.EventRenewal,
			Invoice: InvoiceMirrorInput{ProviderPaymentID: id, AmountCents: 1240, VATCents: 260, TotalCents: 1500, Currency: "EUR",
				Status: "paid", DocumentType: "invoice", BillingCountry: "BE", OdooSyncStatus: billingstate.OdooPending},
			UsageAnchorAt: anchor, NewSubscription: replaced}); err != nil {
			t.Fatalf("apply renewal: %v", err)
		}
	}
	t.Run("an anchor", func(t *testing.T) {
		o := uniqueOrgID(t)
		seedBilling(t, c, o, "business", billingstate.StatusPastDue, 100000, next)
		anchor := now.Add(-3 * 24 * time.Hour)
		renew(o, &anchor, "sub_seed", false)
		ob := mustGetBilling(t, c, o)
		if ob.UsageAnchorAt == nil || !ob.UsageAnchorAt.Equal(anchor) || ob.LastPaymentAt == nil || !ob.LastPaymentAt.Equal(now) {
			t.Fatalf("anchor %v, last payment %v; want the meter from %v and the payment at %v", ob.UsageAnchorAt, ob.LastPaymentAt, anchor, now)
		}
		if got := ob.UsageAnchor(); got == nil || !got.Equal(anchor) {
			t.Errorf("UsageAnchor %v, want %v", got, anchor)
		}
		if ob.BillingSubscriptionID != "sub_seed" {
			t.Errorf("subscription %q, want sub_seed kept", ob.BillingSubscriptionID)
		}
	})
	t.Run("no anchor", func(t *testing.T) {
		o := uniqueOrgID(t)
		seedBilling(t, c, o, "business", billingstate.StatusActive, 100000, next)
		setBilling(t, c, o, "usage_anchor_at = NOW() - interval '40 days'")
		renew(o, nil, "sub_seed", false)
		if ob := mustGetBilling(t, c, o); ob.UsageAnchorAt != nil {
			t.Errorf("anchor %v after a renewal with none, want cleared: the meter counts from the payment", ob.UsageAnchorAt)
		}
	})
	t.Run("a replacement subscription", func(t *testing.T) {
		o := uniqueOrgID(t)
		seedBilling(t, c, o, "business", billingstate.StatusPastDue, 100000, next)
		renew(o, nil, "sub_kept_day", true)
		if ob := mustGetBilling(t, c, o); ob.BillingSubscriptionID != "sub_kept_day" {
			t.Errorf("subscription %q, want the replacement stored", ob.BillingSubscriptionID)
		}
	})
}
