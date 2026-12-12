//go:build !community

package api

import (
	"context"
	"encoding/json"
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
	"github.com/ciphera/pulse-backend/internal/database"
)

// The card change while Mollie's subscription is live, and what its checkout did (design
// an internal note, changes 2 and 3), end to end against Postgres
// (TEST_DATABASE_URL; named *Billing*, so CI's `-run 'Billing'` runs them).

// liveThenCancelled is Mollie's subscription as Mollie states it: live until the card change cancels it, ended after. calls
// records each call in order ("cancel", "list", "checkout").
type liveThenCancelled struct {
	status string
	calls  []string
	// afterCancel, when set, is Mollie's list of the team's payments once the subscription is cancelled: a retry Mollie
	// made between the first read and the cancellation.
	afterCancel []billing.MolliePaymentSummary
}

func (l *liveThenCancelled) mock(payments []billing.MolliePaymentSummary, cancelErr error) *mockMollie {
	m := &mockMollie{
		getSubscription: func(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
			return billing.MollieSchedule{SubscriptionID: subscriptionID, Status: l.status, AmountCents: 2420, Currency: "EUR"}, nil
		},
		cancelSubscription: func(context.Context, string, string) error {
			l.calls = append(l.calls, "cancel")
			if cancelErr != nil {
				return cancelErr
			}
			l.status = "canceled"
			return nil
		},
		listCustomerPayments: func(context.Context, string, time.Time) ([]billing.MolliePaymentSummary, error) {
			l.calls = append(l.calls, "list")
			if l.afterCancel != nil && l.status == "canceled" {
				return l.afterCancel, nil
			}
			return payments, nil
		},
	}
	m.onFirstPayment = func() { l.calls = append(l.calls, "checkout") }
	return m
}

// TestBillingUpdatePaymentMethod_LiveSubscriptionIsTakenOver (change 3, B): a past-due team whose subscription Mollie
// still charges has it ended before the checkout opens, recorded as a takeover, and the checkout then asks for the open
// amount. Mollie's payments are read before the cancel and again after it, and the cancel precedes the checkout's
// creation, so Mollie cannot charge the renewal again once the checkout is open. A retry Mollie created moments before
// the click, not yet recorded on the row, is found by the first read: nothing is cancelled, the retry is recorded, and
// the checkout is a plain card change. A retry made between the first read and the cancel is found by the second: a
// plain card change, the takeover given back. Mollie refusing the cancel starts no checkout (502) and gives the takeover
// back. A team cancelling, or with a payment in flight on the row, keeps today's plain card change and nothing is
// cancelled.
//
// MUTATION CHECK: drop the takeover step from UpdatePaymentMethodHandler, and the live case asks for no amount (the
// subscription stays live) and records no takeover; drop the first read, and the moments-before case cancels the
// subscription under the retry; drop the second read, and the in-between case asks for the amount too.
func TestBillingUpdatePaymentMethod_LiveSubscriptionIsTakenOver(t *testing.T) {
	db := webhookTestDB(t)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	newTeam := func(t *testing.T) string {
		orgID := webhookOrgID(t)
		seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now().Add(20*24*time.Hour)))
		markPastDue(t, db, orgID, 3*24*time.Hour)
		return orgID
	}

	t.Run("taken over, then the open amount", func(t *testing.T) {
		orgID := newTeam(t)
		live := &liveThenCancelled{status: "active"}
		mock := live.mock(nil, nil)
		billing.SetMollieClientForTest(mock)
		if w := postUpdatePaymentMethod(db, orgID); w.Code != http.StatusOK {
			t.Fatalf("code = %d (%s)", w.Code, w.Body.String())
		}
		if got := strings.Join(live.calls, ","); got != "list,cancel,list,checkout" {
			t.Errorf("calls %s, want the read of the payments, the cancel, the read again, then the checkout", got)
		}
		if mock.firstPaymentAmountCents != 2420 || mock.firstPaymentMetadata["type"] != billing.PaymentTypeDunningCure {
			t.Errorf("checkout asks %d as %q, want the open amount 2420 as dunning_cure", mock.firstPaymentAmountCents, mock.firstPaymentMetadata["type"])
		}
		if ob := mustBillingRow(t, db, orgID); ob.RenewalTakeoverAt == nil {
			t.Error("no takeover recorded; the reconciler would count the tries from the failure")
		}
	})
	t.Run("a retry of Mollie's created moments before the click", func(t *testing.T) {
		orgID := newTeam(t)
		live := &liveThenCancelled{status: "active"}
		retry := billing.MolliePaymentSummary{ID: "tr_mollie_retry", Status: "pending", SubscriptionID: "sub_wh", Method: "directdebit",
			CreatedAt: time.Now().Add(-time.Minute), Metadata: map[string]string{}}
		mock := live.mock([]billing.MolliePaymentSummary{retry}, nil)
		billing.SetMollieClientForTest(mock)
		if w := postUpdatePaymentMethod(db, orgID); w.Code != http.StatusOK {
			t.Fatalf("code = %d (%s)", w.Code, w.Body.String())
		}
		if got := strings.Join(live.calls, ","); got != "list,checkout" {
			t.Errorf("calls %s, want the read of the payments and a checkout, nothing cancelled", got)
		}
		if mock.firstPaymentCount != 1 || mock.firstPaymentAmountCents != 0 || mock.firstPaymentMetadata["type"] != "mandate_update" {
			t.Errorf("checkout asks %d as %q, want a plain card change", mock.firstPaymentAmountCents, mock.firstPaymentMetadata["type"])
		}
		ob := mustBillingRow(t, db, orgID)
		if ob.RenewalTakeoverAt != nil || ob.MollieRetryPaymentID != "tr_mollie_retry" {
			t.Errorf("takeover %v, Mollie's retry %q; want no takeover and the retry recorded", ob.RenewalTakeoverAt, ob.MollieRetryPaymentID)
		}
	})
	t.Run("a retry of Mollie's made between the read and the cancel", func(t *testing.T) {
		orgID := newTeam(t)
		live := &liveThenCancelled{status: "active", afterCancel: []billing.MolliePaymentSummary{{ID: "tr_mollie_retry", Status: "pending",
			SubscriptionID: "sub_wh", Method: "directdebit", CreatedAt: time.Now().Add(-time.Second), Metadata: map[string]string{}}}}
		mock := live.mock(nil, nil)
		billing.SetMollieClientForTest(mock)
		if w := postUpdatePaymentMethod(db, orgID); w.Code != http.StatusOK {
			t.Fatalf("code = %d (%s)", w.Code, w.Body.String())
		}
		if got := strings.Join(live.calls, ","); got != "list,cancel,list,checkout" {
			t.Errorf("calls %s, want the read, the cancel, the read again, then the checkout", got)
		}
		if mock.firstPaymentAmountCents != 0 || mock.firstPaymentMetadata["type"] != "mandate_update" {
			t.Errorf("checkout asks %d as %q, want a plain card change", mock.firstPaymentAmountCents, mock.firstPaymentMetadata["type"])
		}
		ob := mustBillingRow(t, db, orgID)
		if ob.RenewalTakeoverAt != nil || ob.MollieRetryPaymentID != "tr_mollie_retry" {
			t.Errorf("takeover %v, Mollie's retry %q; want the takeover given back and the retry recorded", ob.RenewalTakeoverAt, ob.MollieRetryPaymentID)
		}
	})
	t.Run("Mollie refuses the cancel", func(t *testing.T) {
		orgID := newTeam(t)
		live := &liveThenCancelled{status: "active"}
		mock := live.mock(nil, errors.New("mollie cancel subscription: 503"))
		billing.SetMollieClientForTest(mock)
		if w := postUpdatePaymentMethod(db, orgID); w.Code != http.StatusBadGateway {
			t.Fatalf("code = %d, want 502", w.Code)
		}
		if mock.firstPaymentCount != 0 {
			t.Errorf("checkouts %d, want none", mock.firstPaymentCount)
		}
		if ob := mustBillingRow(t, db, orgID); ob.RenewalTakeoverAt != nil {
			t.Errorf("takeover %v after a refused cancel, want given back", ob.RenewalTakeoverAt)
		}
	})
	for _, tc := range []struct {
		name string
		set  string
	}{
		{"cancelling", "cancel_at_period_end = TRUE"},
		{"a retry of Mollie's on the row", "mollie_retry_payment_id = 'tr_mollie_retry'"},
		{"a try of Pulse's in flight", "renewal_retries = 2, renewal_retry_payment_id = 'tr_try'"},
	} {
		t.Run("unchanged: "+tc.name, func(t *testing.T) {
			orgID := newTeam(t)
			if _, err := db.GetDB().ExecContext(context.Background(), `UPDATE organization_billing SET `+tc.set+` WHERE organization_id = $1`, orgID); err != nil {
				t.Fatal(err)
			}
			live := &liveThenCancelled{status: "active"}
			mock := live.mock(nil, nil)
			billing.SetMollieClientForTest(mock)
			if w := postUpdatePaymentMethod(db, orgID); w.Code != http.StatusOK {
				t.Fatalf("code = %d (%s)", w.Code, w.Body.String())
			}
			if len(live.calls) != 1 || live.calls[0] != "checkout" || mock.firstPaymentAmountCents != 0 {
				t.Errorf("calls %v, amount %d; want only a plain card change", live.calls, mock.firstPaymentAmountCents)
			}
		})
	}
}

// TestBillingWebhookOpenAmount_PaidOnALiveSubscriptionEndsIt (change 3): an open amount paid while the team's
// subscription is still live (a checkout opened before the card change took the renewal over, or a race) ends that
// subscription and starts a new one, so Mollie cannot charge the period again: exactly one subscription afterwards, and
// a replayed webhook leaves one.
//
// MUTATION CHECK: return openAmountPointSubscription for the live case again, and the live subscription is only pointed
// at the new card (no cancel, no new subscription).
func TestBillingWebhookOpenAmount_PaidOnALiveSubscriptionEndsIt(t *testing.T) {
	db := webhookTestDB(t)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	orgID := webhookOrgID(t)
	seedKeepDayTeam(t, db, orgID, keepDayFailedAt)
	paymentID := "tr_cure_live_" + orgID
	status, cancelled := "active", []string{}
	mock := &mockMollie{
		getSubscription: func(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
			if subscriptionID == "sub_new" {
				return billing.MollieSchedule{SubscriptionID: subscriptionID, Status: "active", AmountCents: 2420, Currency: "EUR"}, nil
			}
			return billing.MollieSchedule{SubscriptionID: subscriptionID, Status: status, AmountCents: 2420, Currency: "EUR"}, nil
		},
		cancelSubscription: func(_ context.Context, _, subscriptionID string) error {
			cancelled = append(cancelled, subscriptionID)
			if subscriptionID == "sub_wh" {
				status = "canceled"
			}
			return nil
		},
		createSubscriptionWithStartDate: startsSubscription,
		listCustomerPayments: func(context.Context, string, time.Time) ([]billing.MolliePaymentSummary, error) {
			return []billing.MolliePaymentSummary{{ID: "tr_renewal", Status: "failed", SubscriptionID: "sub_wh", MandateID: "mdt_saved",
				Method: "directdebit", CreatedAt: keepDayRenewalAt, Metadata: map[string]string{}}}, nil
		},
		getPayment: openAmountPaidOn(orgID, paymentID, keepDayPaidAt, false),
	}
	billing.SetMollieClientForTest(mock)
	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("code = %d (%s)", w.Code, w.Body.String())
	}
	if strings.Join(cancelled, ",") != "sub_wh" || mock.subCreateCount != 1 {
		t.Fatalf("cancelled %v, subscriptions started %d; want the live one ended and one new one", cancelled, mock.subCreateCount)
	}
	ob := mustBillingRow(t, db, orgID)
	if ob.BillingSubscriptionID != "sub_new" || ob.SubscriptionStatus != billingstate.StatusActive {
		t.Errorf("subscription %q, status %s; want sub_new, active", ob.BillingSubscriptionID, ob.SubscriptionStatus)
	}
	if len(mock.mandateSets) != 1 || !strings.HasSuffix(mock.mandateSets[0], "/sub_new/mdt_new") {
		t.Errorf("mandate pins %v, want only the new subscription pinned to the new card", mock.mandateSets)
	}
	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK || mock.subCreateCount != 1 {
		t.Errorf("the replay: code %d, %d subscriptions started; want 200 and still one", w.Code, mock.subCreateCount)
	}
}

// getPaymentMethodUpdateStatus is GET /api/billing/payment-method-update for orgID.
func getPaymentMethodUpdateStatus(t *testing.T, db *database.Client, orgID string) map[string]string {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("organizationID", orgID); c.Next() })
	router.GET("/status", PaymentMethodUpdateStatusHandler(db))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/status", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status code = %d (%s)", w.Code, w.Body.String())
	}
	var got map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got
}

// TestBillingPaymentMethodUpdateStatus_SaysWhatTheCheckoutDid (change 2): the answer for a stored update carries
// `outcome` beside `state`: a plain card change is method_updated, a checkout that paid the open amount and restored the
// plan is plan_restored, one that paid while nothing could be restored is paid_not_restored. The cure writes it in its
// own transaction, so a replayed webhook changes nothing.
//
// MUTATION CHECK: answer method_updated for every stored update, and the two paid cases fail.
func TestBillingPaymentMethodUpdateStatus_SaysWhatTheCheckoutDid(t *testing.T) {
	db := webhookTestDB(t)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	ctx := context.Background()

	t.Run("plan_restored, and a replay keeps it", func(t *testing.T) {
		orgID := webhookOrgID(t)
		seedKeepDayTeam(t, db, orgID, keepDayFailedAt)
		paymentID := "tr_checkout_" + orgID
		if err := db.RecordPaymentMethodUpdate(ctx, orgID, paymentID); err != nil {
			t.Fatal(err)
		}
		billing.SetMollieClientForTest(&mockMollie{getSubscription: endedSubscription, createSubscriptionWithStartDate: startsSubscription,
			getPayment: openAmountPaidOn(orgID, paymentID, keepDayPaidAt, false)})
		for i := 0; i < 2; i++ {
			if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
				t.Fatalf("webhook %d: code = %d (%s)", i, w.Code, w.Body.String())
			}
			if got := getPaymentMethodUpdateStatus(t, db, orgID); got["state"] != "updated" || got["outcome"] != "plan_restored" {
				t.Errorf("after webhook %d: %v, want updated / plan_restored", i, got)
			}
		}
	})
	t.Run("paid_not_restored", func(t *testing.T) {
		orgID := webhookOrgID(t)
		seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(keepDayRenewalAt))
		paymentID := "tr_checkout_" + orgID
		if err := db.RecordPaymentMethodUpdate(ctx, orgID, paymentID); err != nil {
			t.Fatal(err)
		}
		billing.SetMollieClientForTest(&mockMollie{
			getSubscription: func(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
				return billing.MollieSchedule{SubscriptionID: subscriptionID, Status: "active", AmountCents: 2420, Currency: "EUR"}, nil
			},
			getPayment: openAmountPaidOn(orgID, paymentID, keepDayPaidAt, false)})
		if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
			t.Fatalf("code = %d (%s)", w.Code, w.Body.String())
		}
		if got := getPaymentMethodUpdateStatus(t, db, orgID); got["state"] != "updated" || got["outcome"] != "paid_not_restored" {
			t.Errorf("%v, want updated / paid_not_restored", got)
		}
	})
	t.Run("method_updated", func(t *testing.T) {
		orgID := webhookOrgID(t)
		seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(keepDayRenewalAt))
		paymentID := "tr_mandate_" + orgID
		if err := db.RecordPaymentMethodUpdate(ctx, orgID, paymentID); err != nil {
			t.Fatal(err)
		}
		billing.SetMollieClientForTest(&mockMollie{getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			p := &mollie.Payment{ID: paymentID, Status: "paid", Amount: &mollie.Amount{Currency: "EUR", Value: "0.00"},
				Metadata: map[string]interface{}{"org_id": orgID, "type": "mandate_update"}}
			p.CustomerID, p.MandateID, p.SequenceType = "cst_wh", "mdt_new", mollie.FirstSequence
			at := keepDayPaidAt
			p.PaidAt = &at
			return p, nil
		}})
		if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
			t.Fatalf("code = %d (%s)", w.Code, w.Body.String())
		}
		if got := getPaymentMethodUpdateStatus(t, db, orgID); got["state"] != "updated" || got["outcome"] != "method_updated" {
			t.Errorf("%v, want updated / method_updated", got)
		}
	})
}
