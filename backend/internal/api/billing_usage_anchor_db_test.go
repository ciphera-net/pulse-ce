//go:build !community

package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/VictorAvelar/mollie-api-go/v4/mollie"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/database"
)

// The event meter after a paid open amount (ruling R244, migration 326), end to end through the payment webhook against
// Postgres (TEST_DATABASE_URL; named *Billing*, so CI's `-run 'Billing'` runs them). The ruled example: the renewal due
// 8 December failed at 04:35:29 UTC (Mollie made the charge at 04:35:25), the team's last payment was the renewal of
// 8 November at 04:35:29, and the open amount was paid on 9 December at 20:42:31. Until this fix the payment moved the
// meter to 9 Dec 20:42:31 to 9 Jan 20:42:31, and the events from the renewal to the payment counted in no window.

var (
	meterRenewalAt = time.Date(2026, time.December, 8, 4, 35, 25, 0, time.UTC)
	meterFailedAt  = time.Date(2026, time.December, 8, 4, 35, 29, 0, time.UTC)
	meterLastPaid  = time.Date(2026, time.November, 8, 4, 35, 29, 0, time.UTC)
	meterPaidAt    = time.Date(2026, time.December, 9, 20, 42, 31, 0, time.UTC)
)

// seedMeterTeam is a past-due team as the example's was: failed at failedAt (seedKeepDayTeam, subscription sub_wh,
// saved card mdt_saved), its last payment the renewal before.
func seedMeterTeam(t *testing.T, db *database.Client, orgID string, failedAt time.Time) {
	t.Helper()
	seedKeepDayTeam(t, db, orgID, failedAt)
	if _, err := db.GetDB().ExecContext(context.Background(), `
		UPDATE organization_billing SET last_payment_at = $2, last_payment_id = 'tr_november' WHERE organization_id = $1`,
		orgID, meterLastPaid); err != nil {
		t.Fatalf("seed the last payment: %v", err)
	}
}

// meterWindow is the event meter's window at now for the team's row, as every reader computes it.
func meterWindow(ob *database.OrganizationBilling, now time.Time) (time.Time, time.Time) {
	start, end, _ := billing.UsageWindow(now, ob.UsageAnchor())
	return start, end
}

// meterSubscriptions is Mollie's answer for the team's subscriptions: sub_wh ended (the renewal failed), the one the
// payment started (sub_new) live and next charged on next.
func meterSubscriptions(next billing.ChargeDate) func(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
	return func(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
		if subscriptionID == "sub_new" {
			return billing.MollieSchedule{SubscriptionID: subscriptionID, Status: "active", NextChargeOn: next, AmountCents: 2420, Currency: "EUR"}, nil
		}
		return endedSubscription(ctx, customerID, subscriptionID)
	}
}

// payOpenAmount has the team's open amount paid at paidAt by way, through the payment webhook: the card change's
// checkout, a Pay now, or one of Pulse's tries of the renewal, with payments as Mollie's list of the customer's
// payments.
func payOpenAmount(t *testing.T, db *database.Client, orgID, way string, paidAt time.Time, payments []billing.MolliePaymentSummary) (*mockMollie, string) {
	t.Helper()
	paymentID := "tr_meter_" + way + "_" + orgID
	mock := &mockMollie{getSubscription: meterSubscriptions(billing.NewChargeDate(2027, time.January, 8)),
		createSubscriptionWithStartDate: startsSubscription,
		listCustomerPayments:            func(context.Context, string, time.Time) ([]billing.MolliePaymentSummary, error) { return payments, nil }}
	switch way {
	case "checkout":
		mock.getPayment = openAmountPaidOn(orgID, paymentID, paidAt, false)
	case "pay_now":
		setPayNowRow(t, db, orgID, paymentID, time.Minute)
		mock.getPayment = openAmountPaidOn(orgID, paymentID, paidAt, true)
	case "try":
		seedRenewalTries(t, db, orgID, 1, nil, paymentID)
		mock.getPayment = renewalTryPayment(orgID, paymentID, "paid", 1, billing.ChargeDateFromTime(meterRenewalAt), "mdt_saved", paidAt)
	default:
		t.Fatalf("no way %q", way)
	}
	billing.SetMollieClientForTest(mock)
	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("%s: code = %d (%s)", way, w.Code, w.Body.String())
	}
	return mock, paymentID
}

// TestBillingWebhookOpenAmount_EventsCountFromTheRenewal: once the open amount is paid, the meter counts from the failed
// renewal, as the paid period does: the example's window is 8 Dec 04:35:29 to 8 Jan 04:35:29, exact to the second,
// through the card change's checkout, a Pay now and a paid try alike, the same window the team was metered over while it
// was past due (the payment moves nothing). last_payment_at still says when the money arrived. A direct debit refused the
// next day counts from the start of the renewal's day, where the paid period starts. With no failed renewal listed at
// Mollie, or one more than a month before the payment, the period is dated from the payment, and so is the meter, as
// before.
//
// MUTATION CHECK: pass no UsageAnchorAt from settleOpenAmount, and every case counts from 9 Dec 20:42:31; pass
// orgBilling.PaymentFailedAt whatever its day, and the direct debit counts from 9 Dec 15:00; keep the anchor when the
// renewal's day is too old, and the last case counts from 8 Jan 04:35:29.
func TestBillingWebhookOpenAmount_EventsCountFromTheRenewal(t *testing.T) {
	db := webhookTestDB(t)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	card := []billing.MolliePaymentSummary{{ID: "tr_renewal", Status: "failed", SubscriptionID: "sub_wh", MandateID: "mdt_saved",
		Method: "creditcard", CreatedAt: meterRenewalAt, Metadata: map[string]string{}}}
	directDebit := []billing.MolliePaymentSummary{{ID: "tr_renewal_dd", Status: "failed", SubscriptionID: "sub_wh", MandateID: "mdt_saved",
		Method: "directdebit", CreatedAt: time.Date(2026, time.December, 8, 0, 27, 36, 0, time.UTC), Metadata: map[string]string{}}}
	renewalMonth := [2]time.Time{meterFailedAt, time.Date(2027, time.January, 8, 4, 35, 29, 0, time.UTC)}
	for _, tc := range []struct {
		name       string
		way        string
		failedAt   time.Time
		paidAt     time.Time
		payments   []billing.MolliePaymentSummary
		wantAnchor *time.Time
		want       [2]time.Time
	}{
		{"the card change's checkout", "checkout", meterFailedAt, meterPaidAt, card, &meterFailedAt, renewalMonth},
		{"a Pay now", "pay_now", meterFailedAt, meterPaidAt, card, &meterFailedAt, renewalMonth},
		{"one of Pulse's tries", "try", meterFailedAt, meterPaidAt, nil, &meterFailedAt, renewalMonth},
		{"a direct debit refused the next day: from the renewal's day", "checkout", time.Date(2026, time.December, 9, 15, 0, 0, 0, time.UTC),
			meterPaidAt, directDebit, ptrTime(time.Date(2026, time.December, 8, 0, 0, 0, 0, time.UTC)),
			[2]time.Time{time.Date(2026, time.December, 8, 0, 0, 0, 0, time.UTC), time.Date(2027, time.January, 8, 0, 0, 0, 0, time.UTC)}},
		{"no failed renewal listed: from the payment, as before", "checkout", meterFailedAt, meterPaidAt, nil, nil,
			[2]time.Time{meterPaidAt, time.Date(2027, time.January, 9, 20, 42, 31, 0, time.UTC)}},
		{"the renewal more than a month before the payment: from the payment, as before", "checkout", meterFailedAt,
			time.Date(2027, time.January, 9, 10, 0, 0, 0, time.UTC), card, nil,
			[2]time.Time{time.Date(2027, time.January, 9, 10, 0, 0, 0, time.UTC), time.Date(2027, time.February, 9, 10, 0, 0, 0, time.UTC)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orgID := webhookOrgID(t)
			seedMeterTeam(t, db, orgID, tc.failedAt)
			before := mustBillingRow(t, db, orgID)
			_, paymentID := payOpenAmount(t, db, orgID, tc.way, tc.paidAt, tc.payments)

			ob := mustBillingRow(t, db, orgID)
			if ob.SubscriptionStatus != billingstate.StatusActive || ob.LastPaymentID != paymentID {
				t.Fatalf("status %q, last payment %q: want active, %s", ob.SubscriptionStatus, ob.LastPaymentID, paymentID)
			}
			if ob.LastPaymentAt == nil || !ob.LastPaymentAt.Equal(tc.paidAt) {
				t.Errorf("last_payment_at = %v, want the payment %v: it keeps saying when the money arrived", ob.LastPaymentAt, tc.paidAt)
			}
			if !sameInstantPtr(ob.UsageAnchorAt, tc.wantAnchor) {
				t.Errorf("usage_anchor_at = %v, want %v", ob.UsageAnchorAt, tc.wantAnchor)
			}
			for _, now := range []time.Time{tc.paidAt, tc.paidAt.Add(24 * time.Hour), tc.want[1].Add(-time.Second)} {
				if start, end := meterWindow(ob, now); !start.Equal(tc.want[0]) || !end.Equal(tc.want[1]) {
					t.Errorf("at %v the meter counts [%v, %v), want [%v, %v)", now, start, end, tc.want[0], tc.want[1])
				}
			}
			if tc.wantAnchor != nil && tc.wantAnchor.Equal(meterFailedAt) {
				// The card case: the payment moved nothing. The window the team was metered over while past due (from
				// the November renewal) is the window after it.
				if start, end := meterWindow(before, meterPaidAt); !start.Equal(tc.want[0]) || !end.Equal(tc.want[1]) {
					t.Errorf("while past due the meter counted [%v, %v), want the same [%v, %v)", start, end, tc.want[0], tc.want[1])
				}
			}
		})
	}
}

// TestBillingWebhookOpenAmount_TheNextRenewalMovesTheMeter: the anchor lasts until the next payment. Paid late through
// the checkout, the team is metered over 8 Dec 04:35:29 to 8 Jan 04:35:29; the renewal of 8 January, paid at 04:35:40,
// moves the meter to itself as every renewal does (8 Jan 04:35:40 to 8 Feb 04:35:40), and the anchor is gone.
//
// MUTATION CHECK: leave usage_anchor_at alone in advanceScheduleTx, and after the renewal the meter still counts from
// 8 Jan 04:35:29, the anchor rolled.
func TestBillingWebhookOpenAmount_TheNextRenewalMovesTheMeter(t *testing.T) {
	db := webhookTestDB(t)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	orgID := webhookOrgID(t)
	seedMeterTeam(t, db, orgID, meterFailedAt)
	card := []billing.MolliePaymentSummary{{ID: "tr_renewal", Status: "failed", SubscriptionID: "sub_wh", MandateID: "mdt_saved",
		Method: "creditcard", CreatedAt: meterRenewalAt, Metadata: map[string]string{}}}
	mock, _ := payOpenAmount(t, db, orgID, "checkout", meterPaidAt, card)
	ob := mustBillingRow(t, db, orgID)
	if ob.BillingSubscriptionID != "sub_new" || ob.UsageAnchorAt == nil || !ob.UsageAnchorAt.Equal(meterFailedAt) {
		t.Fatalf("after the open amount: subscription %q, anchor %v; want sub_new, %v", ob.BillingSubscriptionID, ob.UsageAnchorAt, meterFailedAt)
	}

	renewedAt := time.Date(2027, time.January, 8, 4, 35, 40, 0, time.UTC)
	renewalID := "tr_meter_january_" + orgID
	mock.getSubscription = meterSubscriptions(billing.NewChargeDate(2027, time.February, 8))
	mock.getPayment = func(ctx context.Context, id string) (*mollie.Payment, error) {
		p := &mollie.Payment{ID: renewalID, Status: "paid", Amount: &mollie.Amount{Currency: "EUR", Value: "24.20"},
			Metadata: map[string]interface{}{"org_id": orgID}}
		p.SubscriptionID, p.CustomerID, p.MandateID, p.SequenceType = "sub_new", "cst_wh", "mdt_new", mollie.RecurringSequence
		at := renewedAt
		p.PaidAt = &at
		return p, nil
	}
	if w := postWebhook(newWebhookRouter(db), renewalID); w.Code != http.StatusOK {
		t.Fatalf("the January renewal: code = %d (%s)", w.Code, w.Body.String())
	}
	ob = mustBillingRow(t, db, orgID)
	if ob.LastPaymentID != renewalID || ob.LastPaymentAt == nil || !ob.LastPaymentAt.Equal(renewedAt) {
		t.Fatalf("last payment %q at %v, want the renewal at %v", ob.LastPaymentID, ob.LastPaymentAt, renewedAt)
	}
	if ob.UsageAnchorAt != nil {
		t.Errorf("usage_anchor_at = %v after the renewal, want none", *ob.UsageAnchorAt)
	}
	wantEnd := time.Date(2027, time.February, 8, 4, 35, 40, 0, time.UTC)
	for _, now := range []time.Time{renewedAt, time.Date(2027, time.January, 20, 0, 0, 0, 0, time.UTC)} {
		if start, end := meterWindow(ob, now); !start.Equal(renewedAt) || !end.Equal(wantEnd) {
			t.Errorf("at %v the meter counts [%v, %v), want [%v, %v)", now, start, end, renewedAt, wantEnd)
		}
	}
}

// sameInstantPtr reports whether two optional instants are both absent or the same instant.
func sameInstantPtr(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}
