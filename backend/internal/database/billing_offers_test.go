//go:build !community

package database

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/billingstate"
)

const offerTestOperator = "11111111-1111-4111-8111-111111111111"

func newTestOffer(t *testing.T, c *Client, orgID string, first, renewal int64) *BillingOffer {
	t.Helper()
	list := int64(29000)
	o, err := c.CreateBillingOffer(context.Background(), BillingOffer{
		OrganizationID: orgID, PlanID: "business", EventLimit: 250000, Interval: "year",
		FirstPriceCents: first, RenewalPriceCents: renewal, ListPriceCents: &list,
		AcceptBy: billingstate.NewChargeDate(2026, time.December, 31), CreatedBy: offerTestOperator,
	})
	if err != nil {
		t.Fatalf("create offer: %v", err)
	}
	return o
}

func cleanupOffers(t *testing.T, c *Client, orgID string) {
	t.Cleanup(func() {
		_, _ = c.getDB().ExecContext(context.Background(), `DELETE FROM billing_offers WHERE organization_id = $1`, orgID)
	})
}

func activateWithOffer(t *testing.T, c *Client, orgID, paymentID, offerID string) {
	t.Helper()
	ctx := context.Background()
	if claimed, err := c.ClaimWebhookEvent(ctx, paymentID, billingstate.EventFirstPayment, orgID); err != nil || !claimed {
		t.Fatalf("claim: claimed=%v err=%v", claimed, err)
	}
	if err := c.ApplySubscriptionActivation(ctx, SubscriptionActivationInput{
		OrgID: orgID, CustomerID: "cst_offer", SubscriptionID: "sub_offer_" + paymentID, PlanID: "business",
		Interval: "year", PageviewLimit: 250000,
		NextChargeOn:  billingstate.ChargeDateFromTime(time.Now().AddDate(1, 0, 0)),
		LastPaymentAt: time.Now(), LastPaymentID: paymentID,
		Invoice: InvoiceMirrorInput{
			ProviderPaymentID: paymentID, AmountCents: 20661, VATCents: 4339, TotalCents: 25000, Currency: "EUR",
			Status: "paid", DocumentType: "invoice", BillingCountry: "ES", VATScenario: "domestic",
			OdooSyncStatus: billingstate.OdooPending, DiscountNetCents: -3306,
		},
		AgreedOfferID:    offerID,
		WebhookPaymentID: paymentID,
		WebhookEventType: billingstate.EventFirstPayment,
	}); err != nil {
		t.Fatalf("activate: %v", err)
	}
}

// One open offer per team; withdrawing frees the slot; a first payment with the offer accepts it, records the
// agreement on the billing row and books the discount line on the invoice row.
func TestBillingOfferLifecycle(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	orgID := uniqueOrgID(t)
	seedBilling(t, c, orgID, "free", "", 10000, billingstate.ChargeDate{})
	cleanupOffers(t, c, orgID)

	first := newTestOffer(t, c, orgID, 25000, 29000)
	if first.Status != "open" || first.ListPriceCents == nil || *first.ListPriceCents != 29000 || first.CreatedBy != offerTestOperator {
		t.Fatalf("stored offer = %+v", first)
	}
	list := int64(29000)
	if _, err := c.CreateBillingOffer(ctx, BillingOffer{OrganizationID: orgID, PlanID: "business", EventLimit: 250000,
		Interval: "year", FirstPriceCents: 24000, RenewalPriceCents: 29000, ListPriceCents: &list,
		AcceptBy: first.AcceptBy, CreatedBy: offerTestOperator}); !errors.Is(err, ErrOfferAlreadyOpen) {
		t.Fatalf("second open offer: err = %v, want ErrOfferAlreadyOpen", err)
	}
	if open, err := c.GetOpenBillingOffer(ctx, orgID); err != nil || open == nil || open.ID != first.ID {
		t.Fatalf("open offer = %+v, %v", open, err)
	}

	if done, err := c.WithdrawBillingOffer(ctx, uniqueOrgID(t), first.ID, offerTestOperator); err != nil || done {
		t.Fatalf("withdraw as another team: done=%v err=%v, want false", done, err)
	}
	if done, err := c.WithdrawBillingOffer(ctx, orgID, first.ID, offerTestOperator); err != nil || !done {
		t.Fatalf("withdraw: done=%v err=%v", done, err)
	}
	if done, _ := c.WithdrawBillingOffer(ctx, orgID, first.ID, offerTestOperator); done {
		t.Fatal("a withdrawn offer cannot be withdrawn twice")
	}
	if open, _ := c.GetOpenBillingOffer(ctx, orgID); open != nil {
		t.Fatalf("no open offer after withdrawal, got %+v", open)
	}

	second := newTestOffer(t, c, orgID, 25000, 29000)
	paymentID := "tr_offer_" + orgID
	activateWithOffer(t, c, orgID, paymentID, second.ID)

	ob := mustGetBilling(t, c, orgID)
	if ob.AgreedOfferID != second.ID || ob.PlanID != "business" || ob.PageviewLimit != 250000 {
		t.Fatalf("billing row: agreed %q plan %s limit %d", ob.AgreedOfferID, ob.PlanID, ob.PageviewLimit)
	}
	got, err := c.GetBillingOffer(ctx, second.ID)
	if err != nil || got.Status != "accepted" || got.AcceptedAt == nil || got.AcceptedPaymentID != paymentID {
		t.Fatalf("accepted offer = %+v, %v", got, err)
	}
	m, err := c.GetInvoiceMirrorByPaymentID(ctx, paymentID)
	if err != nil || m == nil || m.DiscountNetCents != -3306 || m.AmountCents != 20661 {
		t.Fatalf("invoice row = %+v, %v", m, err)
	}
	all, err := c.ListBillingOffers(ctx, orgID)
	if err != nil || len(all) != 2 || all[0].ID != second.ID || all[1].Status != "withdrawn" || all[1].WithdrawnBy != offerTestOperator {
		t.Fatalf("list = %+v, %v", all, err)
	}
}

// A first payment for an offer withdrawn between its checkout and the webhook still accepts it: money moved.
func TestBillingOfferAcceptsAnOfferWithdrawnInFlight(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	orgID := uniqueOrgID(t)
	seedBilling(t, c, orgID, "free", "", 10000, billingstate.ChargeDate{})
	cleanupOffers(t, c, orgID)

	o := newTestOffer(t, c, orgID, 25000, 29000)
	if done, err := c.WithdrawBillingOffer(ctx, orgID, o.ID, offerTestOperator); err != nil || !done {
		t.Fatalf("withdraw: %v %v", done, err)
	}
	activateWithOffer(t, c, orgID, "tr_inflight_"+orgID, o.ID)
	got, _ := c.GetBillingOffer(ctx, o.ID)
	if got.Status != "accepted" || got.WithdrawnAt != nil {
		t.Fatalf("offer = %+v, want accepted with the withdrawal cleared", got)
	}
}

// A checkout at the price list leaves any old agreement, and a plan change (upgrade, or a scheduled change applied at
// renewal) ends the current one.
func TestBillingOfferAgreementEndsOnListPriceAndPlanChange(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	orgID := uniqueOrgID(t)
	seedBilling(t, c, orgID, "free", "", 10000, billingstate.ChargeDate{})
	cleanupOffers(t, c, orgID)

	o := newTestOffer(t, c, orgID, 25000, 25000)
	activateWithOffer(t, c, orgID, "tr_a_"+orgID, o.ID)
	if mustGetBilling(t, c, orgID).AgreedOfferID != o.ID {
		t.Fatal("agreement not recorded")
	}

	// A scheduled plan change applied at renewal ends it.
	renewal := "tr_r_" + orgID
	if claimed, err := c.ClaimWebhookEvent(ctx, renewal, billingstate.EventRenewal, orgID); err != nil || !claimed {
		t.Fatalf("claim renewal: %v %v", claimed, err)
	}
	if err := c.ApplyRenewal(ctx, RenewalInput{
		OrgID: orgID, CustomerID: "cst_offer", SubscriptionID: "sub_new",
		NextChargeOn:  billingstate.ChargeDateFromTime(time.Now().AddDate(1, 0, 0)),
		LastPaymentAt: time.Now(), LastPaymentID: renewal,
		PendingPlanID: "business", PendingLimit: 100000, PendingInterval: "year",
		Invoice: InvoiceMirrorInput{ProviderPaymentID: renewal, AmountCents: 15702, VATCents: 3298, TotalCents: 19000,
			Currency: "EUR", Status: "paid", DocumentType: "invoice", BillingCountry: "BE", VATScenario: "domestic",
			OdooSyncStatus: billingstate.OdooPending},
		WebhookPaymentID: renewal, WebhookEventType: billingstate.EventRenewal,
	}); err != nil {
		t.Fatalf("renewal: %v", err)
	}
	if got := mustGetBilling(t, c, orgID).AgreedOfferID; got != "" {
		t.Fatalf("agreement after the scheduled plan change = %q, want none", got)
	}

	// A new checkout at the price list writes no agreement either.
	activateWithOffer(t, c, orgID, "tr_list_"+orgID, "")
	if got := mustGetBilling(t, c, orgID).AgreedOfferID; got != "" {
		t.Fatalf("agreement after a list-price checkout = %q, want none", got)
	}
}

// When the subscription ends, the agreement ends with it: a canceled team is on the free plan, and a later checkout
// writes its own.
func TestBillingOfferAgreementEndsWithTheSubscription(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	orgID := uniqueOrgID(t)
	seedBilling(t, c, orgID, "free", "", 10000, billingstate.ChargeDate{})
	cleanupOffers(t, c, orgID)
	o := newTestOffer(t, c, orgID, 25000, 25000)
	activateWithOffer(t, c, orgID, "tr_end_"+orgID, o.ID)
	if err := c.ApplyImmediateCancel(ctx, orgID, freeTier()); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if got := mustGetBilling(t, c, orgID).AgreedOfferID; got != "" {
		t.Fatalf("agreement after the subscription ended = %q, want none", got)
	}
}
