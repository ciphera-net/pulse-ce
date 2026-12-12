//go:build !community

package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/VictorAvelar/mollie-api-go/v4/mollie"
	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
)

// A past-due workspace pays its open amount in the card-change checkout (the dunning cure). These tests are DB-backed
// and named *Billing* so CI's `-run 'Billing'` selection runs them against Postgres.

// markPastDue puts a seeded workspace into dunning: a failed renewal recorded failedAgo ago.
func markPastDue(t *testing.T, db *database.Client, orgID string, failedAgo time.Duration) {
	t.Helper()
	if _, err := db.GetDB().ExecContext(context.Background(), `
		UPDATE organization_billing SET subscription_status = 'past_due', payment_failed_at = $2 WHERE organization_id = $1`,
		orgID, time.Now().Add(-failedAgo)); err != nil {
		t.Fatalf("mark past due: %v", err)
	}
}

// postUpdatePaymentMethod drives UpdatePaymentMethodHandler for one workspace.
func postUpdatePaymentMethod(db *database.Client, orgID string) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("userID", "00000000-0000-4000-8000-0000000000aa")
		c.Set("organizationID", orgID)
		c.Next()
	})
	router.POST("/update-payment-method", UpdatePaymentMethodHandler(db, &config.Config{FrontendURL: "https://pulse.test", PulseAppURL: "https://pulse.test"}))
	req := httptest.NewRequest(http.MethodPost, "/update-payment-method", strings.NewReader(`{"method":"creditcard"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

// subscriptionCharging is a live Mollie subscription that charges amount (EUR) and next charges on next.
func subscriptionCharging(amountCents int64, next billing.ChargeDate) func(context.Context, string, string) (billing.MollieSchedule, error) {
	return func(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
		return billing.MollieSchedule{SubscriptionID: subscriptionID, Status: "active", NextChargeOn: next, AmountCents: amountCents, Currency: "EUR"}, nil
	}
}

func TestBillingUpdatePaymentMethod_PastDuePaysTheOpenAmount(t *testing.T) {
	db := webhookTestDB(t)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	for _, tc := range []struct {
		name        string
		status      string
		failed      bool
		mollie      string // the subscription's status at Mollie
		wantCents   int64
		wantType    string
		wantDiverge float64
	}{
		{"past_due_pays_the_open_amount", billingstate.StatusPastDue, true, "active", 2420, "dunning_cure", 0},
		{"active_is_a_plain_card_change", billingstate.StatusActive, false, "active", 0, "mandate_update", 0},
		{"past_due_without_a_recorded_failure", billingstate.StatusPastDue, false, "active", 0, "mandate_update", 0},
		// Mollie ended the subscription after its retries: the open amount is still owed, and paying it starts a new one
		// (F15); until 06-12-2026 this was a plain card change, and the team dropped to free on day 14.
		{"subscription_ended_at_mollie_still_pays_the_open_amount", billingstate.StatusPastDue, true, "canceled", 2420, "dunning_cure", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orgID := webhookOrgID(t)
			seedWebhookBilling(t, db, orgID, "business", tc.status, 100000, billing.ChargeDateFromTime(time.Now().Add(20*24*time.Hour)))
			if tc.failed {
				markPastDue(t, db, orgID, 9*24*time.Hour)
			}
			// Mollie's subscription as Mollie states it, cancelled once the card change ends it (design 10-12-2026, change 3).
			status, cancels := tc.mollie, 0
			mock := &mockMollie{
				getSubscription: func(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
					return billing.MollieSchedule{SubscriptionID: subscriptionID, Status: status, AmountCents: 2420, Currency: "EUR"}, nil
				},
				cancelSubscription: func(context.Context, string, string) error { cancels++; status = "canceled"; return nil },
			}
			billing.SetMollieClientForTest(mock)
			before := divergenceCount(t)

			if w := postUpdatePaymentMethod(db, orgID); w.Code != http.StatusOK {
				t.Fatalf("code = %d, want 200 (body %s)", w.Code, w.Body.String())
			}
			if mock.firstPaymentCount != 1 {
				t.Fatalf("checkouts created = %d, want 1", mock.firstPaymentCount)
			}
			if mock.firstPaymentAmountCents != tc.wantCents || mock.firstPaymentMetadata["type"] != tc.wantType {
				t.Errorf("checkout asks %d cents as %q, want %d as %q", mock.firstPaymentAmountCents, mock.firstPaymentMetadata["type"], tc.wantCents, tc.wantType)
			}
			if mock.firstPaymentMetadata["org_id"] != orgID {
				t.Errorf("metadata org_id = %q, want %q", mock.firstPaymentMetadata["org_id"], orgID)
			}
			if tc.wantCents > 0 && (mock.firstPaymentCurrency != "EUR" || mock.firstPaymentDescription != "Pulse Analytics business month") {
				t.Errorf("open amount checkout: currency %q, description %q", mock.firstPaymentCurrency, mock.firstPaymentDescription)
			}
			if got := divergenceCount(t) - before; got != tc.wantDiverge {
				t.Errorf("divergence counted %v times, want %v", got, tc.wantDiverge)
			}
			// Only a past-due team's live subscription is ended before its checkout asks for the open amount.
			wantCancels := 0
			if tc.wantCents > 0 && tc.mollie == "active" {
				wantCancels = 1
			}
			if cancels != wantCancels {
				t.Errorf("subscription cancelled %d times, want %d", cancels, wantCancels)
			}
		})
	}
}

// TestBillingUpdatePaymentMethod_UnreadableSubscriptionRefuses: a past-due workspace whose subscription cannot be read
// gets no checkout at all, never a card change that charges nothing while the workspace runs out its dunning window.
func TestBillingUpdatePaymentMethod_UnreadableSubscriptionRefuses(t *testing.T) {
	db := webhookTestDB(t)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	for _, tc := range []struct {
		name string
		read func(context.Context, string, string) (billing.MollieSchedule, error)
	}{
		{"mollie_down", func(context.Context, string, string) (billing.MollieSchedule, error) {
			return billing.MollieSchedule{}, errors.New("connection reset by peer")
		}},
		{"no_amount", func(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
			return billing.MollieSchedule{SubscriptionID: subscriptionID, Status: "active"}, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orgID := webhookOrgID(t)
			seedWebhookBilling(t, db, orgID, "business", billingstate.StatusPastDue, 100000, billing.ChargeDate{})
			markPastDue(t, db, orgID, 2*24*time.Hour)
			mock := &mockMollie{getSubscription: tc.read}
			billing.SetMollieClientForTest(mock)

			if w := postUpdatePaymentMethod(db, orgID); w.Code != http.StatusInternalServerError {
				t.Fatalf("code = %d, want 500", w.Code)
			}
			if mock.firstPaymentCount != 0 {
				t.Errorf("a checkout was created (%d cents) for a workspace whose open amount is unknown", mock.firstPaymentAmountCents)
			}
		})
	}
}

// curePayment is the open amount paid in the card-change checkout, as Mollie returns it.
func curePayment(orgID, paymentID, mandateID, value string) func(ctx context.Context, id string) (*mollie.Payment, error) {
	return func(ctx context.Context, id string) (*mollie.Payment, error) {
		p := &mollie.Payment{
			ID:       paymentID,
			Status:   "paid",
			Amount:   &mollie.Amount{Currency: "EUR", Value: value},
			Metadata: map[string]interface{}{"org_id": orgID, "type": "dunning_cure"},
		}
		p.CustomerID = "cst_wh"
		p.MandateID = mandateID
		p.SequenceType = mollie.FirstSequence
		paid := time.Now().Add(-time.Minute)
		p.PaidAt = &paid
		return p, nil
	}
}

// TestBillingWebhookDunningCure_KeepsThePlan: the open amount paid in the card change's checkout keeps the plan. The
// team's subscription is still live here, so it is ended and replaced on the new card (design 10-12-2026, change 3):
// pointed at the card and left running, Mollie could still retry the failed renewal on it and charge the period again.
// Mollie lists no failed renewal here, so the new subscription counts from the payment.
func TestBillingWebhookDunningCure_KeepsThePlan(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now().Add(-9*24*time.Hour)))
	markPastDue(t, db, orgID, 9*24*time.Hour)
	paymentID := "tr_cure_" + orgID
	next := billing.ChargeDateFromTime(time.Now().Add(21 * 24 * time.Hour))
	var cancelled []string
	mock := &mockMollie{getPayment: curePayment(orgID, paymentID, "mdt_cure", "24.20"), getSubscription: subscriptionCharging(2420, next),
		cancelSubscription: func(_ context.Context, _, subscriptionID string) error {
			cancelled = append(cancelled, subscriptionID)
			return nil
		}}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	router := newWebhookRouter(db)
	completedBefore, paidBefore := webhookEventCount(t, billingstate.EventDunningCure, "completed"), paymentCount(t, "cure", "paid")

	if w := postWebhook(router, paymentID); w.Code != http.StatusOK {
		t.Fatalf("cure: code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	ob, err := db.GetOrganizationBilling(ctx, orgID)
	if err != nil || ob == nil {
		t.Fatalf("get billing: %v", err)
	}
	if ob.SubscriptionStatus != billingstate.StatusActive || ob.PaymentFailedAt != nil {
		t.Errorf("status %q, payment_failed_at %v: want active and cleared", ob.SubscriptionStatus, ob.PaymentFailedAt)
	}
	if ob.PlanID != "business" || ob.PageviewLimit != 100000 {
		t.Errorf("plan %q/%d, want business/100000 kept", ob.PlanID, ob.PageviewLimit)
	}
	if ob.BillingMandateID != "mdt_cure" || ob.LastPaymentID != paymentID || ob.LastPaymentAt == nil {
		t.Errorf("mandate %q, last payment %q at %v", ob.BillingMandateID, ob.LastPaymentID, ob.LastPaymentAt)
	}
	if len(cancelled) != 1 || cancelled[0] != "sub_wh" || mock.subCreateCount != 1 || ob.BillingSubscriptionID != "sub_mock" {
		t.Errorf("cancelled %v, %d subscription(s) started, stored %q; want the live sub_wh ended and replaced by sub_mock",
			cancelled, mock.subCreateCount, ob.BillingSubscriptionID)
	}
	if want := billing.AddIntervalDate(billing.ChargeDateFromTime(*ob.LastPaymentAt), "month"); !ob.NextChargeOn.Equal(want) || !mock.proposedStart.Equal(want) {
		t.Errorf("next_charge_on = %s (proposed %s), want one month after the payment, %s", ob.NextChargeOn, mock.proposedStart, want)
	}
	if len(mock.mandateSets) != 1 || mock.mandateSets[0] != "cst_wh/sub_mock/mdt_cure" {
		t.Errorf("subscription pointed at %v, want [cst_wh/sub_mock/mdt_cure]", mock.mandateSets)
	}
	mirror, err := db.GetInvoiceMirrorByPaymentID(ctx, paymentID)
	if err != nil || mirror == nil {
		t.Fatalf("mirror: %v %v", mirror, err)
	}
	if mirror.TotalCents != 2420 || mirror.AmountCents != 2000 || mirror.VATCents != 420 || mirror.Status != "paid" {
		t.Errorf("mirror %d = %d + %d (%s), want 2420 = 2000 + 420 paid", mirror.TotalCents, mirror.AmountCents, mirror.VATCents, mirror.Status)
	}
	if done, err := db.HasCompletedClaim(ctx, paymentID); err != nil || !done {
		t.Errorf("claim completed = %v (%v), want true", done, err)
	}
	if got := webhookEventCount(t, billingstate.EventDunningCure, "completed") - completedBefore; got != 1 {
		t.Errorf("dunning_cure completed counted %v, want 1", got)
	}
	if got := paymentCount(t, "cure", "paid") - paidBefore; got != 1 {
		t.Errorf("cure payments counted %v, want 1", got)
	}

	// A redelivery is a duplicate: nothing applied twice, Mollie not asked again.
	if w := postWebhook(router, paymentID); w.Code != http.StatusOK {
		t.Fatalf("redelivery: code = %d, want 200", w.Code)
	}
	if len(mock.mandateSets) != 1 {
		t.Errorf("a duplicate delivery moved the subscription again: %v", mock.mandateSets)
	}
}

// TestBillingWebhookDunningCure_AppliesThePendingPlan: the missed renewal was the one that would have applied a
// scheduled downgrade, so paying it late applies it, as the renewal would have.
func TestBillingWebhookDunningCure_AppliesThePendingPlan(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 1000000, billing.ChargeDateFromTime(time.Now().Add(-3*24*time.Hour)))
	markPastDue(t, db, orgID, 3*24*time.Hour)
	if err := db.SetPendingPlanChange(ctx, orgID, "business", 100000, "month"); err != nil {
		t.Fatalf("pending change: %v", err)
	}
	paymentID := "tr_cure_pending_" + orgID
	mock := &mockMollie{getPayment: curePayment(orgID, paymentID, "mdt_cure", "24.20"),
		getSubscription: subscriptionCharging(2420, billing.ChargeDateFromTime(time.Now().Add(27*24*time.Hour)))}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	ob, err := db.GetOrganizationBilling(ctx, orgID)
	if err != nil || ob == nil {
		t.Fatalf("get billing: %v", err)
	}
	if ob.SubscriptionStatus != billingstate.StatusActive || ob.PageviewLimit != 100000 || ob.PendingPlanID != "" {
		t.Errorf("status %q, limit %d, pending %q: want active, the pending 100000 applied, nothing pending",
			ob.SubscriptionStatus, ob.PageviewLimit, ob.PendingPlanID)
	}
}

// TestBillingWebhookDunningCure_AfterTheExpiryRevivesNothing: a cure paid after the dunning expiry moved the
// workspace to the free plan books the money and alerts, and never restores a plan whose subscription is canceled.
func TestBillingWebhookDunningCure_AfterTheExpiryRevivesNothing(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "free", billingstate.StatusCanceled, 5000, billing.ChargeDate{})
	if _, err := db.GetDB().ExecContext(ctx, `UPDATE organization_billing SET payment_failed_at = NOW() - interval '15 days' WHERE organization_id = $1`, orgID); err != nil {
		t.Fatalf("seed: %v", err)
	}
	paymentID := "tr_cure_late_" + orgID
	asked := 0
	mock := &mockMollie{
		getPayment: curePayment(orgID, paymentID, "mdt_late", "24.20"),
		setSubscriptionMandate: func(ctx context.Context, customerID, subscriptionID, mandateID string) error {
			asked++
			return nil
		},
		getSubscription: func(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
			return billing.MollieSchedule{SubscriptionID: subscriptionID, Status: "canceled", AmountCents: 2420, Currency: "EUR"}, nil
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	before := divergenceCount(t)

	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	ob, err := db.GetOrganizationBilling(ctx, orgID)
	if err != nil || ob == nil {
		t.Fatalf("get billing: %v", err)
	}
	if ob.SubscriptionStatus != billingstate.StatusCanceled || ob.PlanID != "free" || ob.PageviewLimit != 5000 {
		t.Errorf("status %q, plan %q/%d: a late cure must not revive the plan", ob.SubscriptionStatus, ob.PlanID, ob.PageviewLimit)
	}
	if asked != 0 {
		t.Errorf("a canceled subscription was sent to Mollie %d times", asked)
	}
	if mirror, err := db.GetInvoiceMirrorByPaymentID(ctx, paymentID); err != nil || mirror == nil || mirror.TotalCents != 2420 {
		t.Errorf("the captured money must be booked: %+v %v", mirror, err)
	}
	if done, err := db.HasCompletedClaim(ctx, paymentID); err != nil || !done {
		t.Errorf("claim completed = %v (%v), want true", done, err)
	}
	if got := divergenceCount(t) - before; got != 1 {
		t.Errorf("divergence counted %v times, want 1", got)
	}
}

// TestBillingWebhookDunningCure_PaidForACancellingTeamStartsNothing: the open amount paid in the card-change checkout
// after the team chose to cancel at the period's end (the checkout was open when it cancelled) starts no subscription on
// the new card and restores nothing: the team is leaving. The money is booked, the card stored, the claim completed and
// the divergence alerted, for a refund. This is the same settle code a paid renewal try reaches
// (TestBillingWebhookRenewalRetry_PaidForACancellingTeamStartsNothing).
//
// MUTATION CHECK: drop the CancelAtPeriodEnd branch from settleOpenAmount, and a subscription is started on the new
// card; drop the cancel condition from ApplyDunningCure, and the team reads active.
func TestBillingWebhookDunningCure_PaidForACancellingTeamStartsNothing(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	failedOn := billing.ChargeDateFromTime(time.Now().Add(-3 * 24 * time.Hour))
	seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, failedOn)
	markPastDue(t, db, orgID, 3*24*time.Hour)
	if err := db.ApplyCancelAtPeriodEnd(ctx, orgID, failedOn.StartOfDayUTC()); err != nil {
		t.Fatalf("cancel at the period's end: %v", err)
	}
	paymentID := "tr_cure_leaving_" + orgID
	mock := &mockMollie{getPayment: curePayment(orgID, paymentID, "mdt_cure", "24.20"), getSubscription: endedSubscription}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	before := divergenceCount(t)

	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	if mock.subCreateCount != 0 || len(mock.mandateSets) != 0 {
		t.Errorf("subscriptions started %d, moved %v; want none for a team that is leaving", mock.subCreateCount, mock.mandateSets)
	}
	ob, err := db.GetOrganizationBilling(ctx, orgID)
	if err != nil || ob == nil {
		t.Fatalf("get billing: %v", err)
	}
	if ob.SubscriptionStatus != billingstate.StatusPastDue || !ob.CancelAtPeriodEnd || ob.PaymentFailedAt == nil || ob.BillingSubscriptionID != "sub_wh" {
		t.Errorf("status %q, cancelling %v, failure %v, subscription %q: nothing may be restored",
			ob.SubscriptionStatus, ob.CancelAtPeriodEnd, ob.PaymentFailedAt, ob.BillingSubscriptionID)
	}
	if ob.BillingMandateID != "mdt_cure" {
		t.Errorf("mandate = %q, want the card the checkout set up (stored in every case)", ob.BillingMandateID)
	}
	if mirror, err := db.GetInvoiceMirrorByPaymentID(ctx, paymentID); err != nil || mirror == nil || mirror.TotalCents != 2420 {
		t.Errorf("the captured money must be booked: %+v %v", mirror, err)
	}
	if done, err := db.HasCompletedClaim(ctx, paymentID); err != nil || !done {
		t.Errorf("claim completed = %v (%v), want true", done, err)
	}
	if got := divergenceCount(t) - before; got != 1 {
		t.Errorf("divergence counted %v times, want 1", got)
	}
}

// TestBillingWebhookDunningCure_MollieDownRetries: a passing Mollie failure while moving the subscription fails the
// claim and cures nothing, so the redelivery does it all; the plan is never kept with the subscription on the old card.
func TestBillingWebhookDunningCure_MollieDownRetries(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now()))
	markPastDue(t, db, orgID, 24*time.Hour)
	paymentID := "tr_cure_down_" + orgID
	down := true
	mock := &mockMollie{
		getPayment:      curePayment(orgID, paymentID, "mdt_cure", "24.20"),
		getSubscription: subscriptionCharging(2420, billing.ChargeDateFromTime(time.Now().Add(29*24*time.Hour))),
		setSubscriptionMandate: func(ctx context.Context, customerID, subscriptionID, mandateID string) error {
			if down {
				return errors.New("connection reset by peer")
			}
			return nil
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	router := newWebhookRouter(db)

	if w := postWebhook(router, paymentID); w.Code != http.StatusInternalServerError {
		t.Fatalf("Mollie down: code = %d, want 500", w.Code)
	}
	if ob, _ := db.GetOrganizationBilling(ctx, orgID); ob == nil || ob.SubscriptionStatus != billingstate.StatusPastDue {
		t.Fatalf("cured while the subscription still charges the old card: %+v", ob)
	}
	if mirror, _ := db.GetInvoiceMirrorByPaymentID(ctx, paymentID); mirror != nil {
		t.Error("booked on a failed attempt")
	}
	down = false
	if w := postWebhook(router, paymentID); w.Code != http.StatusOK {
		t.Fatalf("redelivery: code = %d, want 200", w.Code)
	}
	if ob, _ := db.GetOrganizationBilling(ctx, orgID); ob == nil || ob.SubscriptionStatus != billingstate.StatusActive {
		t.Fatalf("after the redelivery the workspace is active: %+v", ob)
	}
}

// failedRenewal is a subscription charge Mollie reports failed at failedAt.
func failedRenewal(orgID, paymentID string, failedAt time.Time) func(ctx context.Context, id string) (*mollie.Payment, error) {
	return func(ctx context.Context, id string) (*mollie.Payment, error) {
		p := &mollie.Payment{
			ID:       paymentID,
			Status:   "failed",
			Amount:   &mollie.Amount{Currency: "EUR", Value: "24.20"},
			Metadata: map[string]interface{}{"org_id": orgID},
		}
		p.SubscriptionID = "sub_wh"
		p.CustomerID = "cst_wh"
		created := failedAt.Add(-time.Minute)
		p.CreatedAt = &created
		p.FailedAt = &failedAt
		return p, nil
	}
}

// TestBillingWebhookPaymentFailure_SupersededFailureIsNotApplied: a failure older than the workspace's last successful
// payment (a later renewal, or a cure) is acknowledged and not applied; a newer one moves the workspace to past_due.
func TestBillingWebhookPaymentFailure_SupersededFailureIsNotApplied(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		failedAt time.Duration // relative to the last successful payment
		want     string
	}{
		{"older_than_the_last_payment", -time.Hour, billingstate.StatusActive},
		{"newer_than_the_last_payment", time.Hour, billingstate.StatusPastDue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orgID := webhookOrgID(t)
			seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now().Add(29*24*time.Hour)))
			lastPaid := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Second)
			if _, err := db.GetDB().ExecContext(ctx, `UPDATE organization_billing SET last_payment_at = $2 WHERE organization_id = $1`, orgID, lastPaid); err != nil {
				t.Fatalf("seed: %v", err)
			}
			paymentID := "tr_fail_" + tc.name + "_" + orgID
			billing.SetMollieClientForTest(&mockMollie{getPayment: failedRenewal(orgID, paymentID, lastPaid.Add(tc.failedAt))})
			t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

			if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
				t.Fatalf("code = %d, want 200 (body %s)", w.Code, w.Body.String())
			}
			ob, err := db.GetOrganizationBilling(ctx, orgID)
			if err != nil || ob == nil {
				t.Fatalf("get billing: %v", err)
			}
			if ob.SubscriptionStatus != tc.want {
				t.Errorf("status = %q, want %q", ob.SubscriptionStatus, tc.want)
			}
			if (ob.PaymentFailedAt != nil) != (tc.want == billingstate.StatusPastDue) {
				t.Errorf("payment_failed_at = %v for status %q", ob.PaymentFailedAt, tc.want)
			}
			if done, err := db.HasCompletedClaim(ctx, paymentID); err != nil || !done {
				t.Errorf("claim completed = %v (%v), want true", done, err)
			}
		})
	}
}
