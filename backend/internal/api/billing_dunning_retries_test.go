//go:build !community

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/VictorAvelar/mollie-api-go/v4/mollie"
	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// Mollie retries a failed renewal up to five times, once a day, each a new payment, then ends the subscription
// (billing audit 06-12-2026, section 6). F13: a retry that fails again tells nobody. F15: paying the open amount after
// Mollie ended the subscription starts a new one on the new payment method.

func TestFailureStartsEpisode(t *testing.T) {
	now := time.Now()
	if !failureStartsEpisode(nil) {
		t.Error("a row that could not be read counts as a new episode: telling a team twice beats telling it never")
	}
	if !failureStartsEpisode(&database.OrganizationBilling{}) {
		t.Error("no open failure: the failure opens an episode")
	}
	if failureStartsEpisode(&database.OrganizationBilling{PaymentFailedAt: &now}) {
		t.Error("an open failure: this one is a retry of it")
	}
}

// TestBillingWebhookPaymentFailure_RetryOfAnOpenFailureSendsNothing: the first failed renewal moves the team to
// past_due and is the one it hears about; Mollie's retry, a new payment that fails too, keeps the failure's first
// moment and sends nothing (F13).
func TestBillingWebhookPaymentFailure_RetryOfAnOpenFailureSendsNothing(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now()))
	first, retry := "tr_fail_first_"+orgID, "tr_fail_retry_"+orgID
	payments := map[string]func(context.Context, string) (*mollie.Payment, error){
		first: failedRenewal(orgID, first, time.Now().Add(-25*time.Hour)),
		retry: failedRenewal(orgID, retry, time.Now().Add(-time.Hour)),
	}
	billing.SetMollieClientForTest(&mockMollie{getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
		get, ok := payments[id]
		if !ok {
			return nil, fmt.Errorf("unknown payment %s", id)
		}
		return get(ctx, id)
	}})
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	router := newWebhookRouter(db)
	skipped := func() float64 {
		return counterValue(t, metrics.BillingDunningEmails.WithLabelValues(dunningSkippedRetry))
	}
	before := skipped()

	if w := postWebhook(router, first); w.Code != http.StatusOK {
		t.Fatalf("first failure: code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	ob, err := db.GetOrganizationBilling(ctx, orgID)
	if err != nil || ob == nil || ob.SubscriptionStatus != billingstate.StatusPastDue || ob.PaymentFailedAt == nil {
		t.Fatalf("after the first failure: %+v (%v), want past_due with payment_failed_at", ob, err)
	}
	firstAt := *ob.PaymentFailedAt
	if got := skipped() - before; got != 0 {
		t.Errorf("the first failure counted %v skipped retries, want 0: it is the one the team hears about", got)
	}

	if w := postWebhook(router, retry); w.Code != http.StatusOK {
		t.Fatalf("retry failure: code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	ob, err = db.GetOrganizationBilling(ctx, orgID)
	if err != nil || ob == nil || ob.SubscriptionStatus != billingstate.StatusPastDue || ob.PaymentFailedAt == nil {
		t.Fatalf("after the retry: %+v (%v), want past_due", ob, err)
	}
	if !ob.PaymentFailedAt.Equal(firstAt) {
		t.Errorf("payment_failed_at moved from %s to %s: the episode starts at its first failure", firstAt, *ob.PaymentFailedAt)
	}
	if got := skipped() - before; got != 1 {
		t.Errorf("the retry counted %v skipped retries, want 1: a retry of an open failure tells nobody", got)
	}
	for _, id := range []string{first, retry} {
		if done, err := db.HasCompletedClaim(ctx, id); err != nil || !done {
			t.Errorf("claim of %s completed = %v (%v), want true", id, done, err)
		}
	}
}

// endedSubscription is the team's stored subscription as Mollie reports it once its retries ran out: cancelled, still
// stating what it charged.
func endedSubscription(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
	if subscriptionID != "sub_wh" {
		return billing.MollieSchedule{}, fmt.Errorf("read of subscription %s, want the stored sub_wh", subscriptionID)
	}
	return billing.MollieSchedule{SubscriptionID: subscriptionID, Status: "canceled", AmountCents: 2420, Currency: "EUR"}, nil
}

// TestBillingWebhookDunningCure_AfterMollieEndedTheSubscriptionStartsANewOne: the open amount paid after Mollie
// ended the subscription keeps the plan: a new subscription at the ended one's amount and the plan's interval, first
// charged after this payment's period, pinned to the new card; the team is active on it (F15).
func TestBillingWebhookDunningCure_AfterMollieEndedTheSubscriptionStartsANewOne(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now().Add(-9*24*time.Hour)))
	markPastDue(t, db, orgID, 9*24*time.Hour)
	paymentID := "tr_cure_ended_" + orgID
	var amount int64
	var interval, description string
	var start billing.ChargeDate
	mock := &mockMollie{
		getPayment:      curePayment(orgID, paymentID, "mdt_new", "24.20"),
		getSubscription: endedSubscription,
		createSubscriptionWithStartDate: func(ctx context.Context, customerID string, amountCents int64, iv, desc, webhookURL string, startDate billing.ChargeDate) (billing.MollieSchedule, error) {
			amount, interval, description, start = amountCents, iv, desc, startDate
			return billing.MollieSchedule{SubscriptionID: "sub_new", Status: "active", NextChargeOn: startDate, AmountCents: amountCents, Currency: "EUR"}, nil
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	router := newWebhookRouter(db)
	divergedBefore := divergenceCount(t)

	if w := postWebhook(router, paymentID); w.Code != http.StatusOK {
		t.Fatalf("cure: code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	if mock.subCreateCount != 1 {
		t.Fatalf("subscriptions started = %d, want 1", mock.subCreateCount)
	}
	if amount != 2420 || interval != "1 month" || description != "Pulse Analytics business month" {
		t.Errorf("new subscription: %d cents every %q as %q, want 2420 every \"1 month\" as \"Pulse Analytics business month\"", amount, interval, description)
	}
	if !start.StartOfDayUTC().After(time.Now()) {
		t.Errorf("the new subscription is first charged on %s, want after this payment's period starts (today)", start)
	}
	if len(mock.mandateSets) != 1 || mock.mandateSets[0] != "cst_wh/sub_new/mdt_new" {
		t.Errorf("mandates set: %v, want only [cst_wh/sub_new/mdt_new]: the new subscription on the new card, the ended one left alone", mock.mandateSets)
	}
	ob, err := db.GetOrganizationBilling(ctx, orgID)
	if err != nil || ob == nil {
		t.Fatalf("get billing: %v", err)
	}
	if ob.SubscriptionStatus != billingstate.StatusActive || ob.PaymentFailedAt != nil {
		t.Errorf("status %q, payment_failed_at %v: want active and cleared", ob.SubscriptionStatus, ob.PaymentFailedAt)
	}
	if ob.BillingSubscriptionID != "sub_new" || ob.BillingMandateID != "mdt_new" || !ob.NextChargeOn.Equal(start) {
		t.Errorf("subscription %q, mandate %q, next charge %s: want sub_new, mdt_new, %s", ob.BillingSubscriptionID, ob.BillingMandateID, ob.NextChargeOn, start)
	}
	if ob.PlanID != "business" || ob.PageviewLimit != 100000 {
		t.Errorf("plan %q/%d, want business/100000 kept", ob.PlanID, ob.PageviewLimit)
	}
	if sub, err := db.GetWebhookCreatedSubscription(ctx, paymentID, billingstate.EventDunningCure); err != nil || sub != "sub_new" {
		t.Errorf("recorded created subscription = %q (%v), want sub_new", sub, err)
	}
	if got := divergenceCount(t) - divergedBefore; got != 0 {
		t.Errorf("divergence counted %v, want 0: the plan is kept and renews", got)
	}

	// A redelivery is a duplicate: no second subscription.
	if w := postWebhook(router, paymentID); w.Code != http.StatusOK {
		t.Fatalf("redelivery: code = %d, want 200", w.Code)
	}
	if mock.subCreateCount != 1 {
		t.Errorf("a duplicate delivery started another subscription: %d", mock.subCreateCount)
	}
}

// TestBillingWebhookDunningCure_ReplacementRetriedCleanly: a new subscription that could not be pinned to the new
// card fails the delivery; the redelivery cancels it before starting another, so one replacement is ever live (F15,
// F-A8).
func TestBillingWebhookDunningCure_ReplacementRetriedCleanly(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now().Add(-6*24*time.Hour)))
	markPastDue(t, db, orgID, 6*24*time.Hour)
	paymentID := "tr_cure_pin_" + orgID
	started := 0
	pinDown := true
	var cancelled []string
	mock := &mockMollie{
		getPayment:      curePayment(orgID, paymentID, "mdt_new", "24.20"),
		getSubscription: endedSubscription,
		createSubscriptionWithStartDate: func(ctx context.Context, customerID string, amountCents int64, iv, desc, webhookURL string, startDate billing.ChargeDate) (billing.MollieSchedule, error) {
			started++
			return billing.MollieSchedule{SubscriptionID: fmt.Sprintf("sub_new_%d", started), Status: "active", NextChargeOn: startDate}, nil
		},
		setSubscriptionMandate: func(ctx context.Context, customerID, subscriptionID, mandateID string) error {
			if pinDown {
				return errors.New("connection reset by peer")
			}
			return nil
		},
		cancelSubscription: func(ctx context.Context, customerID, subscriptionID string) error {
			cancelled = append(cancelled, subscriptionID)
			return nil
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	router := newWebhookRouter(db)

	if w := postWebhook(router, paymentID); w.Code != http.StatusInternalServerError {
		t.Fatalf("pin failed: code = %d, want 500", w.Code)
	}
	if ob, _ := db.GetOrganizationBilling(ctx, orgID); ob == nil || ob.SubscriptionStatus != billingstate.StatusPastDue {
		t.Fatalf("cured on a replacement that could charge the old card: %+v", ob)
	}
	if sub, err := db.GetWebhookCreatedSubscription(ctx, paymentID, billingstate.EventDunningCure); err != nil || sub != "sub_new_1" {
		t.Fatalf("recorded created subscription = %q (%v), want sub_new_1", sub, err)
	}
	if mirror, _ := db.GetInvoiceMirrorByPaymentID(ctx, paymentID); mirror != nil {
		t.Error("booked on a failed attempt")
	}

	pinDown = false
	if w := postWebhook(router, paymentID); w.Code != http.StatusOK {
		t.Fatalf("redelivery: code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	if len(cancelled) != 1 || cancelled[0] != "sub_new_1" {
		t.Errorf("cancelled %v, want [sub_new_1]: the failed attempt's subscription", cancelled)
	}
	ob, err := db.GetOrganizationBilling(ctx, orgID)
	if err != nil || ob == nil || ob.SubscriptionStatus != billingstate.StatusActive || ob.BillingSubscriptionID != "sub_new_2" {
		t.Fatalf("after the redelivery: %+v (%v), want active on sub_new_2", ob, err)
	}
	if len(mock.mandateSets) != 1 || mock.mandateSets[0] != "cst_wh/sub_new_2/mdt_new" {
		t.Errorf("mandates set: %v, want [cst_wh/sub_new_2/mdt_new]", mock.mandateSets)
	}
}
