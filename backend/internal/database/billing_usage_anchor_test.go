//go:build !community

package database

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/billingstate"
)

// Where the event meter counts from (usage_anchor_at, migration 326), against the real SQL (TEST_DATABASE_URL; named
// TestBilling*, so CI's database selection runs them): a paid open amount stores the anchor it is given, in both of its
// branches and only for a team it cures; every statement that writes last_payment_at clears it (the next renewal, a
// first payment, an open amount dated from the payment); every read path carries it.

// usageAnchorCure applies a paid open amount for orgID, paid at paidAt, with anchor as the meter's anchor (nil: none).
func usageAnchorCure(t *testing.T, c *Client, orgID, paymentID string, paidAt time.Time, pendingPlan string, anchor *time.Time) bool {
	t.Helper()
	ctx := context.Background()
	if claimed, err := c.ClaimWebhookEvent(ctx, paymentID, billingstate.EventDunningCure, orgID); err != nil || !claimed {
		t.Fatalf("claim: %v %v", claimed, err)
	}
	in := DunningCureInput{
		RenewalInput: RenewalInput{
			OrgID: orgID, CustomerID: "cst_seed", SubscriptionID: "sub_seed",
			NextChargeOn: billingstate.NewChargeDate(2027, time.January, 8), LastPaymentAt: paidAt, LastPaymentID: paymentID,
			Invoice: InvoiceMirrorInput{
				ProviderPaymentID: paymentID, AmountCents: 2000, VATCents: 420, TotalCents: 2420, Currency: "EUR",
				Status: "paid", DocumentType: "invoice", BillingCountry: "BE", OdooSyncStatus: billingstate.OdooPending,
			},
			WebhookPaymentID: paymentID, WebhookEventType: billingstate.EventDunningCure,
		},
		MandateID:     "mdt_cure",
		UsageAnchorAt: anchor,
	}
	if pendingPlan != "" {
		in.PendingPlanID, in.PendingLimit, in.PendingInterval = pendingPlan, 10000, "month"
	}
	applied, err := c.ApplyDunningCure(ctx, in)
	if err != nil {
		t.Fatalf("ApplyDunningCure: %v", err)
	}
	return applied
}

// seedUsageAnchorTeam is a past-due team whose last payment was the renewal before the one that failed.
func seedUsageAnchorTeam(t *testing.T, c *Client, orgID string, status string, lastPaid time.Time) {
	t.Helper()
	seedBilling(t, c, orgID, "business", status, 100000, billingstate.NewChargeDate(2026, time.December, 8))
	if _, err := c.getDB().ExecContext(context.Background(), `
		UPDATE organization_billing SET payment_failed_at = $2, last_payment_at = $3 WHERE organization_id = $1`,
		orgID, time.Date(2026, time.December, 8, 4, 35, 29, 0, time.UTC), lastPaid); err != nil {
		t.Fatalf("seed: %v", err)
	}
}

func sameTime(a, b *time.Time) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && a.Equal(*b))
}

// TestBillingUsageAnchor_TheCureStoresIt: a cured team stores the anchor it was given beside the payment, in the plain
// branch and in the branch that applies a pending plan, and the meter reads it; a team the payment does not cure (not
// past due) keeps its row as it was, anchor included; an open amount dated from the payment stores none and clears one
// left by an earlier cure.
//
// MUTATION CHECK: write the anchor before last_payment_at (whose statement clears it), and the cured cases store none;
// leave the anchor alone in updateOrgLastPaymentAtTx, and the pending branch keeps an earlier cure's anchor.
func TestBillingUsageAnchor_TheCureStoresIt(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	lastPaid := time.Date(2026, time.November, 8, 4, 35, 29, 0, time.UTC)
	paidAt := time.Date(2026, time.December, 9, 20, 42, 31, 0, time.UTC)
	anchor := time.Date(2026, time.December, 8, 4, 35, 29, 0, time.UTC)
	earlier := time.Date(2026, time.October, 8, 4, 35, 29, 0, time.UTC)
	for _, tc := range []struct {
		name        string
		status      string
		pendingPlan string
		anchor      *time.Time
		stored      *time.Time // an anchor already on the row, from an earlier cure
		wantApplied bool
		wantAnchor  *time.Time
		wantFrom    time.Time // what the meter counts from
	}{
		{"cured: the anchor is stored", billingstate.StatusPastDue, "", &anchor, nil, true, &anchor, anchor},
		{"cured with a pending plan: the anchor is stored", billingstate.StatusPastDue, "solo", &anchor, &earlier, true, &anchor, anchor},
		{"cured, dated from the payment: no anchor, an earlier one cleared", billingstate.StatusPastDue, "", nil, &earlier, true, nil, paidAt},
		{"cured with a pending plan, dated from the payment: an earlier one cleared", billingstate.StatusPastDue, "solo", nil, &earlier, true, nil, paidAt},
		{"not past due: nothing cured, the row's anchor kept", billingstate.StatusActive, "", &anchor, &earlier, false, &earlier, earlier},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orgID := uniqueOrgID(t)
			seedUsageAnchorTeam(t, c, orgID, tc.status, lastPaid)
			if tc.stored != nil {
				if _, err := c.getDB().ExecContext(ctx, `UPDATE organization_billing SET usage_anchor_at = $2 WHERE organization_id = $1`,
					orgID, *tc.stored); err != nil {
					t.Fatalf("seed the earlier anchor: %v", err)
				}
			}
			if applied := usageAnchorCure(t, c, orgID, "tr_ua_cure_"+orgID, paidAt, tc.pendingPlan, tc.anchor); applied != tc.wantApplied {
				t.Fatalf("applied = %v, want %v", applied, tc.wantApplied)
			}
			ob := mustGetBilling(t, c, orgID)
			if !sameTime(ob.UsageAnchorAt, tc.wantAnchor) {
				t.Errorf("usage_anchor_at = %v, want %v", ob.UsageAnchorAt, tc.wantAnchor)
			}
			wantPaid := paidAt
			if !tc.wantApplied {
				wantPaid = lastPaid
			}
			if ob.LastPaymentAt == nil || !ob.LastPaymentAt.Equal(wantPaid) {
				t.Errorf("last_payment_at = %v, want %v: it keeps saying when money arrived", ob.LastPaymentAt, wantPaid)
			}
			if got := ob.UsageAnchor(); got == nil || !got.Equal(tc.wantFrom) {
				t.Errorf("the meter counts from %v, want %v", got, tc.wantFrom)
			}
		})
	}
}

// TestBillingUsageAnchor_EveryPaymentAfterItClearsIt: the anchor lasts until the next payment moves the meter to itself,
// whichever statement writes last_payment_at: the next renewal (plain, or applying a pending plan) and a first payment.
// A renewal for a team with no anchor leaves none (the team meters from its payments, as before).
//
// MUTATION CHECK: leave usage_anchor_at alone in advanceScheduleTx, and the plain renewal keeps metering from the cure's
// anchor after the renewal was paid.
func TestBillingUsageAnchor_EveryPaymentAfterItClearsIt(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	anchor := time.Date(2026, time.December, 8, 4, 35, 29, 0, time.UTC)
	renewedAt := time.Date(2027, time.January, 8, 4, 35, 40, 0, time.UTC)
	invoice := func(paymentID string) InvoiceMirrorInput {
		return InvoiceMirrorInput{ProviderPaymentID: paymentID, AmountCents: 2000, VATCents: 420, TotalCents: 2420, Currency: "EUR",
			Status: "paid", DocumentType: "invoice", BillingCountry: "BE", OdooSyncStatus: billingstate.OdooPending}
	}
	for _, tc := range []struct {
		name      string
		hasAnchor bool
		event     string
		apply     func(orgID, paymentID string) error
	}{
		{"the next renewal", true, billingstate.EventRenewal, func(orgID, paymentID string) error {
			return c.ApplyRenewal(ctx, RenewalInput{OrgID: orgID, CustomerID: "cst_seed", SubscriptionID: "sub_seed",
				NextChargeOn: billingstate.NewChargeDate(2027, time.February, 8), LastPaymentAt: renewedAt, LastPaymentID: paymentID,
				Invoice: invoice(paymentID), WebhookPaymentID: paymentID, WebhookEventType: billingstate.EventRenewal})
		}},
		{"the next renewal, applying a pending plan", true, billingstate.EventRenewal, func(orgID, paymentID string) error {
			return c.ApplyRenewal(ctx, RenewalInput{OrgID: orgID, CustomerID: "cst_seed", SubscriptionID: "sub_seed",
				NextChargeOn: billingstate.NewChargeDate(2027, time.February, 8), LastPaymentAt: renewedAt, LastPaymentID: paymentID,
				PendingPlanID: "solo", PendingLimit: 10000, PendingInterval: "month",
				Invoice: invoice(paymentID), WebhookPaymentID: paymentID, WebhookEventType: billingstate.EventRenewal})
		}},
		{"a first payment", true, billingstate.EventFirstPayment, func(orgID, paymentID string) error {
			return c.ApplySubscriptionActivation(ctx, SubscriptionActivationInput{OrgID: orgID, CustomerID: "cst_seed",
				SubscriptionID: "sub_again", PlanID: "business", Interval: "month", PageviewLimit: 100000,
				NextChargeOn: billingstate.NewChargeDate(2027, time.February, 8), LastPaymentAt: renewedAt, LastPaymentID: paymentID,
				Invoice: invoice(paymentID), WebhookPaymentID: paymentID, WebhookEventType: billingstate.EventFirstPayment})
		}},
		{"a renewal for a team that never had an anchor", false, billingstate.EventRenewal, func(orgID, paymentID string) error {
			return c.ApplyRenewal(ctx, RenewalInput{OrgID: orgID, CustomerID: "cst_seed", SubscriptionID: "sub_seed",
				NextChargeOn: billingstate.NewChargeDate(2027, time.February, 8), LastPaymentAt: renewedAt, LastPaymentID: paymentID,
				Invoice: invoice(paymentID), WebhookPaymentID: paymentID, WebhookEventType: billingstate.EventRenewal})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orgID := uniqueOrgID(t)
			seedBilling(t, c, orgID, "business", billingstate.StatusActive, 100000, billingstate.NewChargeDate(2027, time.January, 8))
			var seeded *time.Time
			if tc.hasAnchor {
				seeded = &anchor
			}
			if _, err := c.getDB().ExecContext(ctx, `
				UPDATE organization_billing SET last_payment_at = $2, usage_anchor_at = $3 WHERE organization_id = $1`,
				orgID, time.Date(2026, time.December, 9, 20, 42, 31, 0, time.UTC), seeded); err != nil {
				t.Fatalf("seed: %v", err)
			}
			if got := mustGetBilling(t, c, orgID).UsageAnchorAt; !sameTime(got, seeded) {
				t.Fatalf("seeded anchor %v, want %v", got, seeded)
			}
			paymentID := "tr_ua_next_" + orgID
			if claimed, err := c.ClaimWebhookEvent(ctx, paymentID, tc.event, orgID); err != nil || !claimed {
				t.Fatalf("claim: %v %v", claimed, err)
			}
			if err := tc.apply(orgID, paymentID); err != nil {
				t.Fatalf("apply: %v", err)
			}
			ob := mustGetBilling(t, c, orgID)
			if ob.UsageAnchorAt != nil {
				t.Errorf("usage_anchor_at = %v after the payment, want none: the payment moves the meter", *ob.UsageAnchorAt)
			}
			if got := ob.UsageAnchor(); got == nil || !got.Equal(renewedAt) {
				t.Errorf("the meter counts from %v, want the payment %v", got, renewedAt)
			}
		})
	}
}

// TestBillingUsageAnchor_EveryReadCarriesIt: the anchor reaches the meter through every read of a billing row: the
// team's row by id and by customer, the usage checker's list and Warden's list.
//
// MUTATION CHECK: leave usage_anchor_at out of ListOrganizationBilling, and Warden's list counts from the payment.
func TestBillingUsageAnchor_EveryReadCarriesIt(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	orgID := uniqueOrgID(t)
	anchor := time.Date(2026, time.December, 8, 4, 35, 29, 0, time.UTC)
	seedBilling(t, c, orgID, "business", billingstate.StatusActive, 100000, billingstate.NewChargeDate(2027, time.January, 8))
	customerID := "cst_ua_" + orgID
	if _, err := c.getDB().ExecContext(ctx, `
		UPDATE organization_billing SET billing_customer_id = $2, last_payment_at = $3, usage_anchor_at = $4 WHERE organization_id = $1`,
		orgID, customerID, time.Date(2026, time.December, 9, 20, 42, 31, 0, time.UTC), anchor); err != nil {
		t.Fatalf("seed: %v", err)
	}
	check := func(path string, ob *OrganizationBilling) {
		t.Helper()
		if ob == nil {
			t.Errorf("%s: the row is missing", path)
			return
		}
		if got := ob.UsageAnchor(); got == nil || !got.Equal(anchor) {
			t.Errorf("%s: the meter counts from %v, want %v", path, got, anchor)
		}
	}
	check("GetOrganizationBilling", mustGetBilling(t, c, orgID))
	byCustomer, err := c.GetOrganizationBillingByCustomerID(ctx, customerID)
	if err != nil {
		t.Fatalf("by customer: %v", err)
	}
	check("GetOrganizationBillingByCustomerID", byCustomer)
	subjects, err := c.ListOrgsForUsageMonitoring(ctx)
	if err != nil {
		t.Fatalf("usage monitoring: %v", err)
	}
	var subject *OrganizationBilling
	for _, s := range subjects {
		if s.OrganizationID == orgID {
			subject = s.Billing
		}
	}
	check("ListOrgsForUsageMonitoring", subject)
	all, err := c.ListOrganizationBilling(ctx)
	if err != nil {
		t.Fatalf("admin list: %v", err)
	}
	var listed *OrganizationBilling
	for _, b := range all {
		if b.OrganizationID == orgID {
			listed = b
		}
	}
	check("ListOrganizationBilling", listed)
}
