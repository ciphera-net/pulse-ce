//go:build !community

package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VictorAvelar/mollie-api-go/v4/mollie"
	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/jobs"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// "Pay now" against Postgres (migration 321): the payment webhook restoring the plan from a paid Pay now through the
// dunning cure's code and forgetting one that did not go through; the failed renewal storing the open amount; the
// route end to end with the webhook's own code; two clicks at once; the billing pass reading back a Pay now whose webhook
// never came. DB-backed and named *Billing*, so CI's `-run 'Billing'` selection runs them.

// seedPayNowTeam is a past-due team (its renewal failed 26 hours ago, Mollie ended sub_wh) with mdt_saved stored as its
// payment method and its open amount, 2420 EUR, known.
func seedPayNowTeam(t *testing.T, db *database.Client, orgID string) {
	t.Helper()
	dueOn := billing.ChargeDateFromTime(time.Now().Add(-26 * time.Hour))
	seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, dueOn)
	markPastDue(t, db, orgID, 26*time.Hour)
	cleanNotices(t, db, orgID)
	if _, err := db.GetDB().ExecContext(context.Background(), `
		UPDATE organization_billing
		   SET billing_mandate_id = 'mdt_saved', open_amount_cents = 2420, open_amount_currency = 'EUR'
		 WHERE organization_id = $1`, orgID); err != nil {
		t.Fatalf("seed the Pay now team: %v", err)
	}
}

// setPayNowRow names a Pay now on the row, started startedAgo ago.
func setPayNowRow(t *testing.T, db *database.Client, orgID, paymentID string, startedAgo time.Duration) {
	t.Helper()
	if _, err := db.GetDB().ExecContext(context.Background(), `
		UPDATE organization_billing SET pay_now_payment_id = $2, pay_now_started_at = $3 WHERE organization_id = $1`,
		orgID, paymentID, time.Now().Add(-startedAgo)); err != nil {
		t.Fatalf("set the Pay now: %v", err)
	}
}

// payNowAt is a Pay now of orgID as Mollie returns it.
func payNowAt(orgID, paymentID, status string) func(ctx context.Context, id string) (*mollie.Payment, error) {
	return func(ctx context.Context, id string) (*mollie.Payment, error) {
		p := &mollie.Payment{
			ID:       paymentID,
			Status:   status,
			Amount:   &mollie.Amount{Currency: "EUR", Value: "24.20"},
			Metadata: map[string]interface{}{"org_id": orgID, "type": "dunning_cure", "source": "pay_now"},
		}
		p.CustomerID, p.MandateID, p.SequenceType = "cst_wh", "mdt_saved", mollie.RecurringSequence
		switch status {
		case "paid":
			paid := time.Now().Add(-time.Minute)
			p.PaidAt = &paid
		case "failed":
			failed := time.Now().Add(-time.Minute)
			p.FailedAt = &failed
		}
		return p, nil
	}
}

// startsSubscription is Mollie starting a new subscription, counted on the mock.
func startsSubscription(ctx context.Context, customerID string, amountCents int64, interval, description, webhookURL string, startDate billing.ChargeDate) (billing.MollieSchedule, error) {
	return billing.MollieSchedule{SubscriptionID: "sub_new", Status: "active", NextChargeOn: startDate, AmountCents: amountCents, Currency: "EUR"}, nil
}

// assertPlanRestored checks a past-due team's row after its open amount was paid through the cure: active, the failure
// ended with its open amount and its Pay now, the new subscription on the saved card, one invoice.
func assertPlanRestored(t *testing.T, db *database.Client, orgID, paymentID string) {
	t.Helper()
	ob := mustBillingRow(t, db, orgID)
	if ob.SubscriptionStatus != billingstate.StatusActive || ob.PaymentFailedAt != nil {
		t.Errorf("status %q, failure %v; want active and cleared", ob.SubscriptionStatus, ob.PaymentFailedAt)
	}
	if ob.PayNowPaymentID != "" || ob.PayNowStartedAt != nil || ob.OpenAmountCents != nil {
		t.Errorf("Pay now %q %v, open amount %v; want all ended with the failure", ob.PayNowPaymentID, ob.PayNowStartedAt, ob.OpenAmountCents)
	}
	if ob.BillingSubscriptionID != "sub_new" || ob.BillingMandateID != "mdt_saved" || ob.LastPaymentID != paymentID {
		t.Errorf("subscription %q, mandate %q, last payment %q; want sub_new on mdt_saved, %s", ob.BillingSubscriptionID, ob.BillingMandateID,
			ob.LastPaymentID, paymentID)
	}
	if ob.PlanID != "business" || ob.PageviewLimit != 100000 {
		t.Errorf("plan %q/%d, want business/100000 kept", ob.PlanID, ob.PageviewLimit)
	}
	if n := invoicesFor(t, db, paymentID); n != 1 {
		t.Errorf("invoices for %s: %d, want 1", paymentID, n)
	}
}

// TestBillingWebhookPayNow_PaidRestoresThePlan: a paid Pay now (a recurring payment on the saved card, typed as the
// dunning cure) restores the plan through the cure's code: active, the failure ended with its open amount and the Pay
// now, Mollie's ended subscription replaced by a new one on the saved card, the renewal booked. A redelivery changes
// nothing.
//
// MUTATION CHECK: route a Pay now away from the cure (a type of its own with no handler), and it is answered as an
// unmatched paid payment and nothing is restored.
func TestBillingWebhookPayNow_PaidRestoresThePlan(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedPayNowTeam(t, db, orgID)
	paymentID := "tr_paynow_paid_" + orgID
	setPayNowRow(t, db, orgID, paymentID, time.Minute)
	mock := &mockMollie{getPayment: payNowAt(orgID, paymentID, "paid"), getSubscription: endedSubscription,
		createSubscriptionWithStartDate: startsSubscription}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	router := newWebhookRouter(db)

	if w := postWebhook(router, paymentID); w.Code != http.StatusOK {
		t.Fatalf("paid Pay now: code = %d (%s)", w.Code, w.Body.String())
	}
	if mock.subCreateCount != 1 || len(mock.mandateSets) != 1 || mock.mandateSets[0] != "cst_wh/sub_new/mdt_saved" {
		t.Fatalf("subscriptions started %d, mandates set %v; want one, pinned to the saved card", mock.subCreateCount, mock.mandateSets)
	}
	assertPlanRestored(t, db, orgID, paymentID)
	if done, err := db.HasCompletedClaim(context.Background(), paymentID); err != nil || !done {
		t.Errorf("claim completed = %v (%v), want true", done, err)
	}
	if n := paymentFailedNotices(t, db, orgID); n != 0 {
		t.Errorf("payment-failed notices = %d, want none", n)
	}
	if w := postWebhook(router, paymentID); w.Code != http.StatusOK {
		t.Fatalf("redelivery: code = %d", w.Code)
	}
	if mock.subCreateCount != 1 || invoicesFor(t, db, paymentID) != 1 {
		t.Errorf("a redelivery applied it again: %d subscriptions, %d invoices", mock.subCreateCount, invoicesFor(t, db, paymentID))
	}
}

// TestBillingWebhookPayNow_DeclinedIsForgotten: a Pay now that did not go through (failed, expired, canceled) is forgotten
// on the row, so the Billing page no longer says a payment is being processed and the next Pay now, try or checkout may
// go ahead; the team stays past due, nobody is told, and its open amount stays. One the row does not name changes
// nothing.
//
// MUTATION CHECK: leave the failed Pay now to markCheckoutFailed (skip endPayNow), and the row still names it.
func TestBillingWebhookPayNow_DeclinedIsForgotten(t *testing.T) {
	db := webhookTestDB(t)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	for _, status := range []string{"failed", "expired", "canceled"} {
		t.Run(status, func(t *testing.T) {
			orgID := webhookOrgID(t)
			seedPayNowTeam(t, db, orgID)
			paymentID := "tr_paynow_" + status + "_" + orgID
			setPayNowRow(t, db, orgID, paymentID, time.Minute)
			billing.SetMollieClientForTest(&mockMollie{getPayment: payNowAt(orgID, paymentID, status)})
			safe := ackCount(t, ackSafeIgnore)

			if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
				t.Fatalf("code = %d (%s)", w.Code, w.Body.String())
			}
			ob := mustBillingRow(t, db, orgID)
			if ob.PayNowPaymentID != "" || ob.PayNowStartedAt != nil {
				t.Errorf("the row still names the Pay now: %q %v", ob.PayNowPaymentID, ob.PayNowStartedAt)
			}
			if ob.SubscriptionStatus != billingstate.StatusPastDue || ob.PaymentFailedAt == nil || ob.OpenAmountCents == nil || *ob.OpenAmountCents != 2420 {
				t.Errorf("status %q, failure %v, open amount %v; want past due as before", ob.SubscriptionStatus, ob.PaymentFailedAt, ob.OpenAmountCents)
			}
			if n := paymentFailedNotices(t, db, orgID); n != 0 {
				t.Errorf("payment-failed notices = %d, want none", n)
			}
			if got := ackCount(t, ackSafeIgnore) - safe; got != 1 {
				t.Errorf("acked as a safe ignore %v times, want 1", got)
			}
		})
	}
	t.Run("not the one the row names", func(t *testing.T) {
		orgID := webhookOrgID(t)
		seedPayNowTeam(t, db, orgID)
		setPayNowRow(t, db, orgID, "tr_paynow_current_"+orgID, time.Minute)
		billing.SetMollieClientForTest(&mockMollie{getPayment: payNowAt(orgID, "tr_paynow_older_"+orgID, "failed")})
		if w := postWebhook(newWebhookRouter(db), "tr_paynow_older_"+orgID); w.Code != http.StatusOK {
			t.Fatalf("code = %d", w.Code)
		}
		if ob := mustBillingRow(t, db, orgID); ob.PayNowPaymentID != "tr_paynow_current_"+orgID {
			t.Errorf("the row names %q, want the current Pay now kept", ob.PayNowPaymentID)
		}
	})
}

// TestBillingWebhookPaymentFailure_StoresTheOpenAmount: a failed renewal stores what it tried to take as the team's
// open amount, once per failure: Mollie's later retry of it keeps the first.
//
// MUTATION CHECK: skip recordOpenAmount in handlePaymentFailure, and the open amount stays unknown.
func TestBillingWebhookPaymentFailure_StoresTheOpenAmount(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now()))
	cleanNotices(t, db, orgID)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	first := "tr_renewal_failed_" + orgID
	billing.SetMollieClientForTest(&mockMollie{getPayment: failedRenewal(orgID, first, time.Now().Add(-time.Minute)),
		getSubscription: subscriptionCharging(2420, billing.ChargeDateFromTime(time.Now()))})

	if w := postWebhook(newWebhookRouter(db), first); w.Code != http.StatusOK {
		t.Fatalf("failed renewal: code = %d (%s)", w.Code, w.Body.String())
	}
	ob := mustBillingRow(t, db, orgID)
	if ob.SubscriptionStatus != billingstate.StatusPastDue || ob.OpenAmountCents == nil || *ob.OpenAmountCents != 2420 || ob.OpenAmountCurrency != "EUR" {
		t.Fatalf("status %q, open amount %v %q; want past due, 2420 EUR", ob.SubscriptionStatus, ob.OpenAmountCents, ob.OpenAmountCurrency)
	}

	retry := "tr_renewal_retry_failed_" + orgID
	billing.SetMollieClientForTest(&mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			p, _ := failedRenewal(orgID, retry, time.Now())(ctx, id)
			p.Amount = &mollie.Amount{Currency: "EUR", Value: "12.10"}
			return p, nil
		},
		getSubscription: subscriptionCharging(2420, billing.ChargeDateFromTime(time.Now())),
	})
	if w := postWebhook(newWebhookRouter(db), retry); w.Code != http.StatusOK {
		t.Fatalf("failed retry: code = %d", w.Code)
	}
	if ob := mustBillingRow(t, db, orgID); ob.OpenAmountCents == nil || *ob.OpenAmountCents != 2420 {
		t.Errorf("open amount %v after a retry, want the failure's 2420 kept", ob.OpenAmountCents)
	}
}

// postPayNowDB drives the real PayNowHandler, the webhook's own code behind it, against Postgres.
func postPayNowDB(db *database.Client, orgID string) *httptest.ResponseRecorder {
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("userID", "00000000-0000-4000-8000-0000000000aa")
		c.Set("organizationID", orgID)
		c.Next()
	})
	router.POST("/pay-now", PayNowHandler(db, lostWebhookConfig(), newTestPaymentProcessor(db)))
	req := httptest.NewRequest(http.MethodPost, "/pay-now", strings.NewReader(payNowBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

// payNowMollieDB is Mollie for a seeded Pay now team: sub_wh ended, mdt_saved valid, the Pay now created as paymentID
// and read back paid.
func payNowMollieDB(orgID, paymentID string) *mockMollie {
	return &mockMollie{
		getSubscription:                 endedSubscription,
		createSubscriptionWithStartDate: startsSubscription,
		getMandate: func(ctx context.Context, customerID, mandateID string) (billing.MollieMandate, error) {
			return billing.MollieMandate{ID: mandateID, Method: "creditcard", Status: "valid"}, nil
		},
		createRecurringPayment: func(context.Context, string, string, int64, string, string, map[string]string) (string, error) {
			return paymentID, nil
		},
		getPayment: payNowAt(orgID, paymentID, "paid"),
	}
}

// TestBillingPayNow_RouteRestoresThePlan: one click, end to end against Postgres. The route claims the open amount on
// the row, charges the saved card, sees it paid and hands it to the webhook's own code, which restores the plan before
// the answer; the webhook arriving after finds its claim done.
func TestBillingPayNow_RouteRestoresThePlan(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedPayNowTeam(t, db, orgID)
	paymentID := "tr_paynow_route_" + orgID
	mock := payNowMollieDB(orgID, paymentID)
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	w := postPayNowDB(db, orgID)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"state":"paid"`) {
		t.Fatalf("answer %d %s, want 200 paid", w.Code, w.Body.String())
	}
	if len(mock.recurringPayments) != 1 || mock.recurringPayments[0].mandateID != "mdt_saved" || mock.recurringPayments[0].amountCents != 2420 {
		t.Fatalf("charges %v, want one of 2420 on mdt_saved", mock.recurringPayments)
	}
	assertPlanRestored(t, db, orgID, paymentID)
	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("the webhook after: code = %d", w.Code)
	}
	if mock.subCreateCount != 1 || invoicesFor(t, db, paymentID) != 1 {
		t.Errorf("the webhook after the route applied it again: %d subscriptions, %d invoices", mock.subCreateCount, invoicesFor(t, db, paymentID))
	}
}

// TestBillingPayNow_TwoClicksChargeOnce: two clicks at once against Postgres: the billing lock and the claim on the row
// let one charge; the other is refused (a Pay now in flight, or nothing owed once the first restored the plan).
//
// MUTATION CHECK: drop the claim's "pay_now_payment_id = ”" and lease conditions (ClaimPayNow), and both clicks charge.
func TestBillingPayNow_TwoClicksChargeOnce(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedPayNowTeam(t, db, orgID)
	paymentID := "tr_paynow_twice_" + orgID
	mock := payNowMollieDB(orgID, paymentID)
	var mu sync.Mutex
	charges := 0
	mock.createRecurringPayment = func(context.Context, string, string, int64, string, string, map[string]string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		charges++
		return paymentID, nil
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	answers := make([]*httptest.ResponseRecorder, 2)
	var wg sync.WaitGroup
	for i := range answers {
		wg.Add(1)
		go func(i int) { defer wg.Done(); answers[i] = postPayNowDB(db, orgID) }(i)
	}
	wg.Wait()
	if charges != 1 {
		t.Fatalf("charged %d times (answers %s / %s), want once", charges, answers[0].Body.String(), answers[1].Body.String())
	}
	paid, refused := 0, 0
	for _, w := range answers {
		switch {
		case w.Code == http.StatusOK && strings.Contains(w.Body.String(), `"state":"paid"`):
			paid++
		case w.Code == http.StatusConflict:
			refused++
		}
	}
	if paid != 1 || refused != 1 {
		t.Errorf("answers %d %s / %d %s, want one paid and one refused", answers[0].Code, answers[0].Body.String(), answers[1].Code, answers[1].Body.String())
	}
	assertPlanRestored(t, db, orgID, paymentID)
}

// TestBillingPayNow_ReadBackAppliesALostWebhook: a Pay now whose webhook never came is read back by the billing pass an
// hour after it started and applied through the webhook's own code: the plan restored once, counted webhook_missed. One
// still open at Mollie (a direct debit) is left for the next pass.
//
// MUTATION CHECK: list Pay nows to read back without the payment named (drop pay_now_payment_id <> ”), and the pass
// reads a claim with no payment; hand the payment over without IsPayNow's check, and the foreign payment is applied.
func TestBillingPayNow_ReadBackAppliesALostWebhook(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedPayNowTeam(t, db, orgID)
	paymentID := "tr_paynow_lost_" + orgID
	setPayNowRow(t, db, orgID, paymentID, 2*time.Hour)
	open := webhookOrgID(t)
	seedPayNowTeam(t, db, open)
	openID := "tr_paynow_open_" + open
	setPayNowRow(t, db, open, openID, 2*time.Hour)

	mock := &mockMollie{getSubscription: endedSubscription, createSubscriptionWithStartDate: startsSubscription,
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			if id == openID {
				return payNowAt(open, openID, "pending")(ctx, id)
			}
			return payNowAt(orgID, paymentID, "paid")(ctx, id)
		}}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	missed := counterValue(t, metrics.BillingPayNow.WithLabelValues(metrics.PayNowWebhookMissed))

	jobs.ReadBackPayNows(ctx, db, mock, newTestPaymentProcessor(db), time.Now())
	assertPlanRestored(t, db, orgID, paymentID)
	if ob := mustBillingRow(t, db, open); ob.PayNowPaymentID != openID || ob.SubscriptionStatus != billingstate.StatusPastDue {
		t.Errorf("the open Pay now: %q, %q; want still named, still past due", ob.PayNowPaymentID, ob.SubscriptionStatus)
	}
	if got := counterValue(t, metrics.BillingPayNow.WithLabelValues(metrics.PayNowWebhookMissed)) - missed; got != 1 {
		t.Errorf("webhook_missed counted %v, want 1", got)
	}
	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK || mock.subCreateCount != 1 {
		t.Errorf("the late webhook: code %d, %d subscriptions; want 200 and still one", w.Code, mock.subCreateCount)
	}
}
