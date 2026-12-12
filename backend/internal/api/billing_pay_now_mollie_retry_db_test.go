//go:build !community

package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/VictorAvelar/mollie-api-go/v4/mollie"
	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/relay"
)

// Against Postgres (TEST_DATABASE_URL; named *Billing*, so CI's `-run 'Billing'` runs them): a Pay now over Mollie's own
// retry of the failed renewal (migration 322), the processing state until the payment webhook settles that retry, a Pay
// now that ends Mollie's retries and is paid, the billing day the open amount keeps (the cure's renewal day), and the
// payment-failed email naming the next try in the webhook's own order.

// liveSubscriptionMollie is Mollie for a seeded Pay now team whose subscription Mollie still charges: sub_wh live
// (EUR 24.20) until it is cancelled, then canceled; payments lists the customer's payments; the saved card valid.
type liveSubscriptionMollie struct {
	*mockMollie
	cancels  int
	canceled bool
}

func newLiveSubscriptionMollie(payments func() []billing.MolliePaymentSummary) *liveSubscriptionMollie {
	m := &liveSubscriptionMollie{mockMollie: &mockMollie{createSubscriptionWithStartDate: startsSubscription}}
	m.getSubscription = func(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
		status := "active"
		if m.canceled {
			status = "canceled"
		}
		return billing.MollieSchedule{SubscriptionID: subscriptionID, Status: status, AmountCents: 2420, Currency: "EUR",
			NextChargeOn: billing.ChargeDateFromTime(time.Now().AddDate(0, 1, -1))}, nil
	}
	m.cancelSubscription = func(ctx context.Context, customerID, subscriptionID string) error {
		m.cancels++
		m.canceled = true
		return nil
	}
	m.listCustomerPayments = func(context.Context, string, time.Time) ([]billing.MolliePaymentSummary, error) {
		return payments(), nil
	}
	m.getMandate = func(ctx context.Context, customerID, mandateID string) (billing.MollieMandate, error) {
		return billing.MollieMandate{ID: mandateID, Method: "directdebit", Status: "valid"}, nil
	}
	return m
}

// subscriptionCharge is a charge of sub_wh for orgID as Mollie returns it (Mollie's own retry of the failed renewal):
// no metadata of Pulse's but the team, a direct debit on the saved mandate.
func subscriptionCharge(orgID, paymentID, status string) func(ctx context.Context, id string) (*mollie.Payment, error) {
	return func(ctx context.Context, id string) (*mollie.Payment, error) {
		p := &mollie.Payment{ID: paymentID, Status: status, Amount: &mollie.Amount{Currency: "EUR", Value: "24.20"},
			Metadata: map[string]interface{}{"org_id": orgID}}
		p.SubscriptionID, p.CustomerID, p.MandateID, p.SequenceType = "sub_wh", "cst_wh", "mdt_saved", mollie.RecurringSequence
		at := time.Now().Add(-time.Minute)
		created := at.Add(-time.Hour)
		p.CreatedAt = &created
		switch status {
		case "paid":
			p.PaidAt = &at
		case "failed":
			p.FailedAt = &at
		case "expired":
			p.ExpiredAt = &at
		case "canceled":
			p.CanceledAt = &at
		}
		return p, nil
	}
}

// TestBillingPayNow_MollieRetryIsProcessingUntilItSettles: a Pay now while Mollie's own retry of the failed renewal is
// pending charges nothing and cancels nothing: the retry is recorded on the row, so the Billing read says a payment is
// being processed and offers no Pay now. When the retry settles, the payment webhook ends that: failed, expired or
// cancelled, the row forgets it (the team still past due with its open amount, nobody told again, Pay now offered once
// more); paid, the renewal is booked and the failure ends with everything it held.
//
// MUTATION CHECK: skip the forgetting in ApplyPaymentFailure (failed, expired) or in the cancelled route, and the read
// still says processing after the retry settled; record nothing in the route, and the read never says it.
func TestBillingPayNow_MollieRetryIsProcessingUntilItSettles(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := webhookTestDB(t)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	for _, settled := range []string{"failed", "expired", "canceled", "paid"} {
		t.Run(settled, func(t *testing.T) {
			orgID := webhookOrgID(t)
			seedPayNowTeam(t, db, orgID)
			retryID := "tr_mollie_retry_" + settled + "_" + orgID
			failedAt := *mustBillingRow(t, db, orgID).PaymentFailedAt
			mock := newLiveSubscriptionMollie(func() []billing.MolliePaymentSummary {
				return []billing.MolliePaymentSummary{{ID: retryID, Status: "pending", SubscriptionID: "sub_wh", MandateID: "mdt_saved",
					CreatedAt: failedAt.Add(time.Hour), Metadata: map[string]string{}}}
			})
			billing.SetMollieClientForTest(mock)

			w := postPayNowDB(db, orgID)
			if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"code":"payment_in_progress"`) {
				t.Fatalf("answer %d %s, want 409 payment_in_progress", w.Code, w.Body.String())
			}
			if mock.cancels != 0 || len(mock.recurringPayments) != 0 || mock.firstPaymentCount != 0 {
				t.Fatalf("cancels %d, charges %d, checkouts %d: want nothing", mock.cancels, len(mock.recurringPayments), mock.firstPaymentCount)
			}
			ob := mustBillingRow(t, db, orgID)
			if ob.MollieRetryPaymentID != retryID {
				t.Fatalf("recorded %q, want %s", ob.MollieRetryPaymentID, retryID)
			}
			if v, _ := payNowViewOf(ob, 14, time.Now()); !v.PaymentProcessing || v.Available {
				t.Fatalf("the read while it settles: processing %v, available %v; want processing, no Pay now", v.PaymentProcessing, v.Available)
			}

			mock.getPayment = subscriptionCharge(orgID, retryID, settled)
			if w := postWebhook(newWebhookRouter(db), retryID); w.Code != http.StatusOK {
				t.Fatalf("the retry's webhook: code = %d (%s)", w.Code, w.Body.String())
			}
			ob = mustBillingRow(t, db, orgID)
			if ob.MollieRetryPaymentID != "" {
				t.Errorf("after the retry was %s the row still records it", settled)
			}
			if settled == "paid" {
				if ob.SubscriptionStatus != billingstate.StatusActive || ob.PaymentFailedAt != nil || invoicesFor(t, db, retryID) != 1 {
					t.Errorf("status %q, failure %v, invoices %d; want the renewal booked and the failure over", ob.SubscriptionStatus,
						ob.PaymentFailedAt, invoicesFor(t, db, retryID))
				}
				return
			}
			if ob.SubscriptionStatus != billingstate.StatusPastDue || ob.PaymentFailedAt == nil || !ob.PaymentFailedAt.Equal(failedAt) ||
				ob.OpenAmountCents == nil || *ob.OpenAmountCents != 2420 {
				t.Errorf("status %q, failure %v, open amount %v; want past due at the first failure, 2420 open", ob.SubscriptionStatus,
					ob.PaymentFailedAt, ob.OpenAmountCents)
			}
			if v, _ := payNowViewOf(ob, 14, time.Now()); v.PaymentProcessing || !v.Available {
				t.Errorf("the read after: processing %v, available %v; want nothing processing, Pay now offered", v.PaymentProcessing, v.Available)
			}
			if n := paymentFailedNotices(t, db, orgID); n != 0 {
				t.Errorf("payment-failed notices = %d, want none: the team heard at the renewal's failure", n)
			}
		})
	}
}

// TestBillingPayNow_EndsMollieRetriesAndKeepsTheRenewalDay: one click, end to end against Postgres, while Mollie's
// subscription is still live and holds nothing in progress. The route cancels the live subscription, reads the payments
// again, charges the saved payment method, sees it paid and hands it to the webhook's own code, which finds the
// subscription ended and starts a new one, first charged one interval after the failed renewal's day (not the day of the
// payment), on the saved method. The webhook arriving after finds its claim done.
//
// MUTATION CHECK: date the cure from the payment (skip failedRenewalDay), and the new subscription starts a month after
// today; skip endMollieRetries, and the subscription is never cancelled.
func TestBillingPayNow_EndsMollieRetriesAndKeepsTheRenewalDay(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedPayNowTeam(t, db, orgID)
	failedAt := *mustBillingRow(t, db, orgID).PaymentFailedAt
	renewalAt := failedAt.Add(-4 * time.Second)
	paymentID := "tr_paynow_override_" + orgID
	mock := newLiveSubscriptionMollie(func() []billing.MolliePaymentSummary {
		return []billing.MolliePaymentSummary{{ID: "tr_renewal_" + orgID, Status: "failed", SubscriptionID: "sub_wh", MandateID: "mdt_saved",
			Method: "directdebit", CreatedAt: renewalAt, Metadata: map[string]string{}}}
	})
	mock.createRecurringPayment = func(context.Context, string, string, int64, string, string, map[string]string) (string, error) {
		if !mock.canceled {
			t.Error("charged before Mollie's subscription was cancelled")
		}
		return paymentID, nil
	}
	mock.getPayment = payNowAt(orgID, paymentID, "paid")
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	w := postPayNowDB(db, orgID)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"state":"paid"`) {
		t.Fatalf("answer %d %s, want 200 paid", w.Code, w.Body.String())
	}
	if mock.cancels != 1 || len(mock.recurringPayments) != 1 {
		t.Fatalf("cancels %d, charges %d; want the subscription cancelled once and one charge", mock.cancels, len(mock.recurringPayments))
	}
	assertPlanRestored(t, db, orgID, paymentID)
	want := billing.AddIntervalDate(billing.ChargeDateFromTime(renewalAt), "month")
	if !mock.proposedStart.Equal(want) {
		t.Errorf("the new subscription is first charged on %s, want %s: one month after the failed renewal's day", mock.proposedStart, want)
	}
	if ob := mustBillingRow(t, db, orgID); !ob.NextChargeOn.Equal(want) {
		t.Errorf("next charge %s, want %s", ob.NextChargeOn, want)
	}
	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK || mock.subCreateCount != 1 {
		t.Errorf("the webhook after: code %d, %d subscriptions; want 200 and still one", w.Code, mock.subCreateCount)
	}
}

// The ruled example (R240): the renewal was due on 8 December, Mollie charged it at 04:35:25 UTC and the failure was
// recorded at 04:35:29; the open amount is paid on 10 December.
var (
	keepDayRenewalAt = time.Date(2026, time.December, 8, 4, 35, 25, 0, time.UTC)
	keepDayFailedAt  = time.Date(2026, time.December, 8, 4, 35, 29, 0, time.UTC)
	keepDayPaidAt    = time.Date(2026, time.December, 10, 9, 12, 0, 0, time.UTC)
)

// seedKeepDayTeam is a team past due since keepDayFailedAt, its subscription sub_wh ended at Mollie.
func seedKeepDayTeam(t *testing.T, db *database.Client, orgID string, failedAt time.Time) {
	t.Helper()
	seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(keepDayRenewalAt))
	if _, err := db.GetDB().ExecContext(context.Background(), `
		UPDATE organization_billing SET subscription_status = 'past_due', payment_failed_at = $2, billing_mandate_id = 'mdt_saved'
		 WHERE organization_id = $1`, orgID, failedAt); err != nil {
		t.Fatalf("seed: %v", err)
	}
}

// openAmountPaidOn is the open amount paid at paidAt as Mollie returns it: the card change's checkout (a first payment
// on a new card), or a Pay now (a recurring payment on the saved method, source pay_now).
func openAmountPaidOn(orgID, paymentID string, paidAt time.Time, payNow bool) func(ctx context.Context, id string) (*mollie.Payment, error) {
	return func(ctx context.Context, id string) (*mollie.Payment, error) {
		md := map[string]interface{}{"org_id": orgID, "type": "dunning_cure"}
		p := &mollie.Payment{ID: paymentID, Status: "paid", Amount: &mollie.Amount{Currency: "EUR", Value: "24.20"}, Metadata: md}
		p.CustomerID, p.MandateID, p.SequenceType = "cst_wh", "mdt_new", mollie.FirstSequence
		if payNow {
			md["source"] = billing.PayNowSource
			p.MandateID, p.SequenceType = "mdt_saved", mollie.RecurringSequence
		}
		at := paidAt
		p.PaidAt = &at
		return p, nil
	}
}

// invoicePeriodStart is the paid period's start booked for a payment.
func invoicePeriodStart(t *testing.T, db *database.Client, paymentID string) time.Time {
	t.Helper()
	var start time.Time
	if err := db.GetDB().QueryRowContext(context.Background(), `SELECT period_start FROM invoices WHERE provider_payment_id = $1`, paymentID).Scan(&start); err != nil {
		t.Fatalf("read the invoice's period: %v", err)
	}
	return start.UTC()
}

// TestBillingWebhookDunningCure_KeepsTheRenewalDay: the open amount pays the failed renewal, so the team keeps its
// billing day: paid on 10 December for the renewal due 8 December, the new subscription is first charged on 8 January,
// and the paid period starts on 8 December. The same for the card change's checkout and for a Pay now (both the cure),
// and for a direct debit whose failure was recorded days after the renewal while Mollie retried it (its retries are not
// the renewal). Mollie listing no failed renewal is the fallback: dated from the payment, 10 January.
//
// MUTATION CHECK: drop failedRenewalDay (the cure dated from the payment), and the first three cases start on 10 January;
// look for the failed renewal among the payments made after the failure too, and the direct debit case starts on 12 January.
func TestBillingWebhookDunningCure_KeepsTheRenewalDay(t *testing.T) {
	db := webhookTestDB(t)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	renewal := billing.MolliePaymentSummary{ID: "tr_renewal", Status: "failed", SubscriptionID: "sub_wh", MandateID: "mdt_old",
		Method: "creditcard", CreatedAt: keepDayRenewalAt, Metadata: map[string]string{}}
	for _, tc := range []struct {
		name      string
		failedAt  time.Time
		payNow    bool
		payments  []billing.MolliePaymentSummary
		wantStart billing.ChargeDate
		wantFrom  time.Time
	}{
		{"the card change's checkout", keepDayFailedAt, false, []billing.MolliePaymentSummary{renewal},
			billing.ChargeDateFromTime(time.Date(2027, 1, 8, 0, 0, 0, 0, time.UTC)), time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)},
		{"a Pay now", keepDayFailedAt, true, []billing.MolliePaymentSummary{renewal},
			billing.ChargeDateFromTime(time.Date(2027, 1, 8, 0, 0, 0, 0, time.UTC)), time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)},
		{"a direct debit recorded failed days later, Mollie's retry after it", time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC), false,
			[]billing.MolliePaymentSummary{
				{ID: "tr_renewal_dd", Status: "failed", SubscriptionID: "sub_wh", MandateID: "mdt_old", Method: "directdebit",
					CreatedAt: time.Date(2026, 12, 8, 0, 27, 36, 0, time.UTC), Metadata: map[string]string{}},
				{ID: "tr_mollie_retry", Status: "failed", SubscriptionID: "sub_wh", MandateID: "mdt_old", Method: "directdebit",
					CreatedAt: time.Date(2026, 12, 10, 0, 27, 36, 0, time.UTC), Metadata: map[string]string{}},
			},
			billing.ChargeDateFromTime(time.Date(2027, 1, 8, 0, 0, 0, 0, time.UTC)), time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)},
		{"no failed renewal listed: dated from the payment", keepDayFailedAt, false, nil,
			billing.ChargeDateFromTime(time.Date(2027, 1, 10, 0, 0, 0, 0, time.UTC)), keepDayPaidAt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orgID := webhookOrgID(t)
			seedKeepDayTeam(t, db, orgID, tc.failedAt)
			paymentID := "tr_open_amount_" + orgID
			payments := tc.payments
			if tc.payNow {
				setPayNowRow(t, db, orgID, paymentID, time.Minute)
			}
			mock := &mockMollie{getPayment: openAmountPaidOn(orgID, paymentID, keepDayPaidAt, tc.payNow), getSubscription: endedSubscription,
				createSubscriptionWithStartDate: startsSubscription,
				listCustomerPayments:            func(context.Context, string, time.Time) ([]billing.MolliePaymentSummary, error) { return payments, nil }}
			billing.SetMollieClientForTest(mock)

			if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
				t.Fatalf("code = %d (%s)", w.Code, w.Body.String())
			}
			if mock.subCreateCount != 1 || !mock.proposedStart.Equal(tc.wantStart) {
				t.Fatalf("subscriptions %d, first charged on %s; want one on %s", mock.subCreateCount, mock.proposedStart, tc.wantStart)
			}
			ob := mustBillingRow(t, db, orgID)
			if ob.SubscriptionStatus != billingstate.StatusActive || !ob.NextChargeOn.Equal(tc.wantStart) || ob.BillingSubscriptionID != "sub_new" {
				t.Errorf("status %q, next charge %s, subscription %q; want active on sub_new, next %s", ob.SubscriptionStatus,
					ob.NextChargeOn, ob.BillingSubscriptionID, tc.wantStart)
			}
			if got := invoicePeriodStart(t, db, paymentID); !got.Equal(tc.wantFrom) {
				t.Errorf("the paid period starts %s, want %s", got, tc.wantFrom)
			}
		})
	}
}

// TestBillingWebhookDunningCure_TheRenewalDayUnreadFailsTheClaim: Mollie not answering the read of the customer's
// payments fails the cure's claim, as an unanswered read of the subscription does: nothing is started or booked, the
// webhook answers 500 and Mollie sends it again, and the delivery after it keeps the renewal day.
//
// MUTATION CHECK: fall back to the payment's day when the read fails, and the first delivery starts a subscription on
// 10 January.
func TestBillingWebhookDunningCure_TheRenewalDayUnreadFailsTheClaim(t *testing.T) {
	db := webhookTestDB(t)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	orgID := webhookOrgID(t)
	seedKeepDayTeam(t, db, orgID, keepDayFailedAt)
	paymentID := "tr_open_amount_unread_" + orgID
	down := true
	mock := &mockMollie{getPayment: openAmountPaidOn(orgID, paymentID, keepDayPaidAt, false), getSubscription: endedSubscription,
		createSubscriptionWithStartDate: startsSubscription,
		listCustomerPayments: func(context.Context, string, time.Time) ([]billing.MolliePaymentSummary, error) {
			if down {
				return nil, &mollie.BaseError{Status: http.StatusServiceUnavailable, Title: "Service Unavailable"}
			}
			return []billing.MolliePaymentSummary{{ID: "tr_renewal", Status: "failed", SubscriptionID: "sub_wh", CreatedAt: keepDayRenewalAt}}, nil
		}}
	billing.SetMollieClientForTest(mock)

	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusInternalServerError {
		t.Fatalf("code = %d, want 500 so Mollie sends it again", w.Code)
	}
	if mock.subCreateCount != 0 || invoicesFor(t, db, paymentID) != 0 {
		t.Fatalf("subscriptions %d, invoices %d: want nothing before the day is known", mock.subCreateCount, invoicesFor(t, db, paymentID))
	}
	if ob := mustBillingRow(t, db, orgID); ob.SubscriptionStatus != billingstate.StatusPastDue {
		t.Fatalf("status %q, want past due until it is applied", ob.SubscriptionStatus)
	}
	down = false
	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("redelivery: code = %d", w.Code)
	}
	if want := billing.ChargeDateFromTime(time.Date(2027, 1, 8, 0, 0, 0, 0, time.UTC)); mock.subCreateCount != 1 || !mock.proposedStart.Equal(want) {
		t.Errorf("subscriptions %d first charged on %s, want one on %s", mock.subCreateCount, mock.proposedStart, want)
	}
}

// TestBillingWebhookPaymentFailure_DunningEmailNamesTheNextTry: the payment webhook lets the team join Pulse's tries
// before it sends the payment-failed email, so the email names the first try when one is scheduled ("We'll try the
// charge again on ...", next_try in the payload: the try's day), and names none when no try is: a subscription Mollie
// still charges (its own retries, on days Pulse does not know), or one fixed to a mandate Mollie revoked with it (no try
// at all). The email goes to the team's owner either way.
//
// MUTATION CHECK: send the email before startRenewalRetries (the order before ruling R237), and the first case has no
// next_try.
func TestBillingWebhookPaymentFailure_DunningEmailNamesTheNextTry(t *testing.T) {
	db := webhookTestDB(t)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	ended := func(mandateID string) func(context.Context, string, string) (billing.MollieSchedule, error) {
		return func(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
			return billing.MollieSchedule{SubscriptionID: subscriptionID, Status: "canceled", AmountCents: 2420, Currency: "EUR", MandateID: mandateID}, nil
		}
	}
	for _, tc := range []struct {
		name    string
		sched   func(context.Context, string, string) (billing.MollieSchedule, error)
		wantTry bool
	}{
		{"Mollie ended an unpinned subscription: a try tomorrow", ended(""), true},
		{"Mollie ended a subscription fixed to a mandate it revoked: no try", ended("mdt_pinned"), false},
		{"Mollie still charges the subscription: its own retries", subscriptionCharging(2420, billing.ChargeDateFromTime(time.Now().AddDate(0, 1, 0))), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orgID := dbtesting.SeedOrg(t, db)
			dbtesting.SeedBuiltinRoles(t, db, orgID)
			owner := dbtesting.SeedOrgMember(t, db, orgID, "owner")
			seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now()))
			cleanNotices(t, db, orgID)
			srv, requests := recordingIris(t, http.StatusOK, `{"status":"sent"}`)
			paymentID := "tr_renewal_declined_" + orgID
			billing.SetMollieClientForTest(&mockMollie{getPayment: failedRenewal(orgID, paymentID, time.Now().Add(-time.Minute)), getSubscription: tc.sched})
			router := gin.New()
			router.POST("/api/webhooks/mollie", MollieWebhookHandler(db, &config.Config{PulseAppURL: "https://pulse.test", FrontendURL: "https://pulse.test"},
				nil, nil, relay.New(srv.URL, "k", nil), nil, func(string) {}, nil))

			if w := postWebhook(router, paymentID); w.Code != http.StatusOK {
				t.Fatalf("code = %d (%s)", w.Code, w.Body.String())
			}
			var email *recordedRequest
			for _, r := range requests() {
				if r.path == "/v1/notify" && r.body["template"] == relay.TemplatePaymentFailed {
					r := r
					email = &r
				}
			}
			if email == nil || email.body["user_id"] != owner {
				t.Fatalf("no payment-failed email to the owner (requests %v)", requests())
			}
			data, _ := email.body["data"].(map[string]any)
			got, has := data["next_try"]
			ob := mustBillingRow(t, db, orgID)
			if !tc.wantTry {
				if has {
					t.Errorf("next_try %v, want none (tries %d, due %v)", got, ob.RenewalRetries, ob.RenewalRetryAt)
				}
				return
			}
			if ob.RenewalRetryAt == nil {
				t.Fatalf("no try scheduled on the row")
			}
			if want := emailDay(*ob.RenewalRetryAt, time.Now()); got != want {
				t.Errorf("next_try %v, want %q (the first try's day)", got, want)
			}
		})
	}
}
