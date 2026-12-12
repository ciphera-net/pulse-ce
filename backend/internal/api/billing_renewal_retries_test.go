//go:build !community

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/VictorAvelar/mollie-api-go/v4/mollie"

	"github.com/ciphera/pulse-backend/internal/alerts"
	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// Pulse's tries of a failed renewal (migration 308) through the payment webhook: a declined renewal whose subscription
// Mollie ended schedules the tries, a live one schedules nothing, a paid try restores the plan on the team's billing
// day, a failed try schedules the next and the fifth gives up, and none of it sends a second dunning email. DB-backed
// (TEST_DATABASE_URL) and named *Billing* for CI's `-run 'Billing'` selection. The billing pass's half (making each try)
// is internal/jobs/billing_renewal_retry*_test.go.

func renewalRetryMetric(t *testing.T, outcome string) float64 {
	t.Helper()
	return counterValue(t, metrics.BillingRenewalRetries.WithLabelValues(outcome))
}

// seedRenewalTries sets a seeded past-due row's tries: retries used, the next due at retryAt (nil: none), the try in
// flight (paymentID, "" for none).
func seedRenewalTries(t *testing.T, db *database.Client, orgID string, retries int, retryAt *time.Time, paymentID string) {
	t.Helper()
	if _, err := db.GetDB().ExecContext(context.Background(), `
		UPDATE organization_billing
		   SET renewal_retries = $2, renewal_retry_at = $3, renewal_retry_payment_id = $4
		 WHERE organization_id = $1`, orgID, retries, retryAt, paymentID); err != nil {
		t.Fatalf("seed renewal tries: %v", err)
	}
}

// renewalTryPayment is one of Pulse's tries (try n) as Mollie returns it, paid or failed at at, made on mandateID, for
// the renewal that was due on dueOn, claimed while the team stored no mandate (a seeded row stores none).
func renewalTryPayment(orgID, paymentID, status string, try int, dueOn billing.ChargeDate, mandateID string, at time.Time) func(ctx context.Context, id string) (*mollie.Payment, error) {
	return renewalTryPaymentClaimedWith(orgID, paymentID, status, try, dueOn, mandateID, "", at)
}

// renewalTryPaymentClaimedWith is renewalTryPayment claimed while the team stored teamMandate as its payment method.
func renewalTryPaymentClaimedWith(orgID, paymentID, status string, try int, dueOn billing.ChargeDate, mandateID, teamMandate string,
	at time.Time) func(ctx context.Context, id string) (*mollie.Payment, error) {
	return func(ctx context.Context, id string) (*mollie.Payment, error) {
		meta := map[string]interface{}{}
		for k, v := range billing.RenewalRetryMetadata(orgID, try, billing.FailedRenewal{PaymentID: "tr_renewal_" + orgID, DueOn: dueOn}, teamMandate) {
			meta[k] = v
		}
		p := &mollie.Payment{ID: paymentID, Status: status, Amount: &mollie.Amount{Currency: "EUR", Value: "24.20"}, Metadata: meta}
		p.CustomerID = "cst_wh"
		p.MandateID = mandateID
		p.SequenceType = mollie.RecurringSequence
		created := at.Add(-time.Minute)
		p.CreatedAt = &created
		switch status {
		case "paid":
			p.PaidAt = &at
		case "expired":
			p.ExpiredAt = &at
		case "canceled":
			p.CanceledAt = &at
		default:
			p.FailedAt = &at
		}
		return p, nil
	}
}

// TestBillingWebhookRenewalRetry_DeclinedRenewalMollieEndedSchedulesTries: a declined renewal whose subscription Mollie
// ended in the same second (the card case) moves the team to past due, tells it once, and schedules Pulse's first try a
// day after the failure; a redelivery changes nothing.
func TestBillingWebhookRenewalRetry_DeclinedRenewalMollieEndedSchedulesTries(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now()))
	cleanNotices(t, db, orgID)
	renewal := "tr_declined_" + orgID
	billing.SetMollieClientForTest(&mockMollie{getPayment: failedRenewal(orgID, renewal, time.Now().Add(-time.Minute)), getSubscription: endedSubscription})
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	router := newWebhookRouter(db)
	scheduled := renewalRetryMetric(t, metrics.RenewalRetryScheduled)

	if w := postWebhook(router, renewal); w.Code != http.StatusOK {
		t.Fatalf("declined renewal: code = %d (%s)", w.Code, w.Body.String())
	}
	ob := mustBillingRow(t, db, orgID)
	if ob.SubscriptionStatus != billingstate.StatusPastDue || ob.PaymentFailedAt == nil {
		t.Fatalf("status %q, failed %v; want past due with the failure recorded", ob.SubscriptionStatus, ob.PaymentFailedAt)
	}
	if ob.RenewalRetries != 0 || ob.RenewalRetryAt == nil || !ob.RenewalRetryAt.Equal(ob.PaymentFailedAt.Add(24*time.Hour)) || ob.RenewalRetryPaymentID != "" {
		t.Errorf("tries %d, next %v, in flight %q; want five left, the first a day after the failure (%s)",
			ob.RenewalRetries, ob.RenewalRetryAt, ob.RenewalRetryPaymentID, ob.PaymentFailedAt.Add(24*time.Hour))
	}
	if got := renewalRetryMetric(t, metrics.RenewalRetryScheduled) - scheduled; got != 1 {
		t.Errorf("scheduled counted %v, want 1", got)
	}
	if n := paymentFailedNotices(t, db, orgID); n != 1 {
		t.Errorf("payment-failed notices = %d, want 1", n)
	}

	firstAt := *ob.RenewalRetryAt
	if w := postWebhook(router, renewal); w.Code != http.StatusOK {
		t.Fatalf("redelivery: code = %d", w.Code)
	}
	if ob := mustBillingRow(t, db, orgID); ob.RenewalRetryAt == nil || !ob.RenewalRetryAt.Equal(firstAt) || ob.RenewalRetries != 0 {
		t.Errorf("a redelivery moved the tries: %d, %v", ob.RenewalRetries, ob.RenewalRetryAt)
	}
}

// TestBillingWebhookRenewalRetry_LiveSubscriptionSchedulesNothing: while Mollie's subscription is live after a failed
// renewal (it retries a SEPA failure itself), Pulse schedules nothing: never two parties charging one period.
//
// MUTATION CHECK: drop the Ended() condition from billing.StartRenewalRetries, and the team joins here.
func TestBillingWebhookRenewalRetry_LiveSubscriptionSchedulesNothing(t *testing.T) {
	db := webhookTestDB(t)
	for _, status := range []string{"active", "suspended"} {
		t.Run(status, func(t *testing.T) {
			orgID := webhookOrgID(t)
			seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now()))
			cleanNotices(t, db, orgID)
			renewal := "tr_sepa_failed_" + orgID
			billing.SetMollieClientForTest(&mockMollie{
				getPayment: failedRenewal(orgID, renewal, time.Now().Add(-time.Minute)),
				getSubscription: func(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
					return billing.MollieSchedule{SubscriptionID: subscriptionID, Status: status, AmountCents: 2420, Currency: "EUR"}, nil
				},
			})
			t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
			mollieRetries := renewalRetryMetric(t, metrics.RenewalRetryMollieRetries)

			if w := postWebhook(newWebhookRouter(db), renewal); w.Code != http.StatusOK {
				t.Fatalf("failed renewal: code = %d (%s)", w.Code, w.Body.String())
			}
			ob := mustBillingRow(t, db, orgID)
			if ob.SubscriptionStatus != billingstate.StatusPastDue {
				t.Errorf("status = %q, want past_due", ob.SubscriptionStatus)
			}
			if ob.RenewalRetries != 0 || ob.RenewalRetryAt != nil || ob.RenewalRetryPaymentID != "" {
				t.Errorf("tries scheduled while Mollie's subscription is %s: %d, %v, %q", status, ob.RenewalRetries, ob.RenewalRetryAt, ob.RenewalRetryPaymentID)
			}
			if got := renewalRetryMetric(t, metrics.RenewalRetryMollieRetries) - mollieRetries; got != 1 {
				t.Errorf("mollie_retries counted %v, want 1", got)
			}
		})
	}
}

// TestBillingWebhookRenewalRetry_RevokedFixedMandateSchedulesNoTry: the 08-12 decline exactly. A card renewal on a
// subscription Pulse had pinned (after a card change) is declined; Mollie ends the subscription in the same second and
// revokes the mandate it was fixed to (410). No try can ever be made (a try charges no other mandate, ruling R171), so
// the team is told once, is recorded with no try, and the Billing read shows no next try; Pay now stays available. A
// redelivery changes nothing. The same decline on a subscription fixed to a mandate Mollie still holds valid schedules
// the tries as before.
//
// MUTATION CHECK: drop the fixed-mandate read from jobs.JoinRenewalRetries, and the revoked case gets a next try a day
// after the failure, shown on the Billing page.
func TestBillingWebhookRenewalRetry_RevokedFixedMandateSchedulesNoTry(t *testing.T) {
	db := webhookTestDB(t)
	for _, tc := range []struct {
		name    string
		mandate func(ctx context.Context, customerID, mandateID string) (billing.MollieMandate, error)
		wantTry bool
	}{
		{"the fixed mandate revoked with the subscription", nil, false},
		{"the fixed mandate still valid", func(ctx context.Context, customerID, mandateID string) (billing.MollieMandate, error) {
			return billing.MollieMandate{ID: mandateID, Method: "creditcard", Status: "valid"}, nil
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orgID := webhookOrgID(t)
			seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now()))
			cleanNotices(t, db, orgID)
			renewal := "tr_declined_pinned_" + orgID
			var mandatesRead []string
			billing.SetMollieClientForTest(&mockMollie{
				getPayment: failedRenewal(orgID, renewal, time.Now().Add(-time.Minute)),
				getSubscription: func(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
					return billing.MollieSchedule{SubscriptionID: subscriptionID, Status: "canceled", AmountCents: 2420, Currency: "EUR",
						MandateID: "mdt_fixed_" + orgID}, nil
				},
				getMandate: func(ctx context.Context, customerID, mandateID string) (billing.MollieMandate, error) {
					mandatesRead = append(mandatesRead, mandateID)
					if tc.mandate == nil {
						return billing.MollieMandate{}, &mollie.BaseError{Status: 410, Title: "Gone", Detail: "The mandate is no longer available"}
					}
					return tc.mandate(ctx, customerID, mandateID)
				},
			})
			t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
			router := newWebhookRouter(db)
			noMandate, scheduled := renewalRetryMetric(t, metrics.RenewalRetryNoMandate), renewalRetryMetric(t, metrics.RenewalRetryScheduled)

			if w := postWebhook(router, renewal); w.Code != http.StatusOK {
				t.Fatalf("declined renewal: code = %d (%s)", w.Code, w.Body.String())
			}
			ob := mustBillingRow(t, db, orgID)
			if ob.SubscriptionStatus != billingstate.StatusPastDue || ob.PaymentFailedAt == nil {
				t.Fatalf("status %q, failed %v; want past due with the failure recorded", ob.SubscriptionStatus, ob.PaymentFailedAt)
			}
			if strings.Join(mandatesRead, " ") != "mdt_fixed_"+orgID {
				t.Errorf("mandates read %v, want the fixed one once", mandatesRead)
			}
			if n := paymentFailedNotices(t, db, orgID); n != 1 {
				t.Errorf("payment-failed notices = %d, want 1", n)
			}
			view, ok := payNowViewOf(ob, 14, time.Now())
			if !ok {
				t.Fatalf("the Billing read carries no past-due view")
			}
			if tc.wantTry {
				if ob.RenewalRetries != 0 || ob.RenewalRetryAt == nil || !ob.RenewalRetryAt.Equal(ob.PaymentFailedAt.Add(24*time.Hour)) || view.NextTryAt == nil {
					t.Errorf("tries %d, next %v, read's next try %v; want five tries, the first a day after the failure, shown",
						ob.RenewalRetries, ob.RenewalRetryAt, view.NextTryAt)
				}
				if got := renewalRetryMetric(t, metrics.RenewalRetryScheduled) - scheduled; got != 1 {
					t.Errorf("scheduled counted %v, want 1", got)
				}
				return
			}
			if ob.RenewalRetries != billing.RenewalRetryLimit || ob.RenewalRetryAt != nil || ob.RenewalRetryPaymentID != "" {
				t.Errorf("tries %d, next %v, in flight %q; want no try left and none due", ob.RenewalRetries, ob.RenewalRetryAt, ob.RenewalRetryPaymentID)
			}
			if view.NextTryAt != nil {
				t.Errorf("the Billing read shows a next try at %s that will never be made", view.NextTryAt)
			}
			if !view.Available || view.OpenAmount == nil || view.OpenAmount.AmountCents != 2420 || view.PaymentProcessing {
				t.Errorf("Pay now available %v, open amount %+v, processing %v; want Pay now offered for the open EUR 24.20",
					view.Available, view.OpenAmount, view.PaymentProcessing)
			}
			if got := renewalRetryMetric(t, metrics.RenewalRetryNoMandate) - noMandate; got != 1 {
				t.Errorf("no_mandate counted %v, want 1", got)
			}
			if got := renewalRetryMetric(t, metrics.RenewalRetryScheduled) - scheduled; got != 0 {
				t.Errorf("scheduled counted %v, want 0", got)
			}

			if w := postWebhook(router, renewal); w.Code != http.StatusOK {
				t.Fatalf("redelivery: code = %d", w.Code)
			}
			if after := mustBillingRow(t, db, orgID); after.RenewalRetries != billing.RenewalRetryLimit || after.RenewalRetryAt != nil {
				t.Errorf("a redelivery moved the tries: %d, %v", after.RenewalRetries, after.RenewalRetryAt)
			}
			if got := renewalRetryMetric(t, metrics.RenewalRetryNoMandate) - noMandate; got != 1 {
				t.Errorf("no_mandate counted %v after the redelivery, want 1", got)
			}
		})
	}
}

// TestBillingWebhookRenewalRetry_PaidTryRestoresThePlan: a paid try restores the plan as the dunning cure does: active,
// the failure and its tries cleared, the missed renewal booked for its own period, and (Mollie had ended the
// subscription) a new one at the ended one's amount and the plan's interval, first charged one interval after the
// failed renewal's day so the billing day stays, pinned to the mandate the try was paid with. A redelivery starts no
// second subscription.
//
// MUTATION CHECK: date the new subscription from the payment (the cure's rule), and the start date is a day late.
func TestBillingWebhookRenewalRetry_PaidTryRestoresThePlan(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	dueOn := billing.ChargeDateFromTime(time.Now().Add(-26 * time.Hour))
	seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, dueOn)
	markPastDue(t, db, orgID, 26*time.Hour)
	cleanNotices(t, db, orgID)
	tryID := "tr_try_paid_" + orgID
	seedRenewalTries(t, db, orgID, 1, nil, tryID)
	var amount int64
	var interval string
	var start billing.ChargeDate
	mock := &mockMollie{
		getPayment:      renewalTryPayment(orgID, tryID, "paid", 1, dueOn, "mdt_renewal_card", time.Now().Add(-time.Minute)),
		getSubscription: endedSubscription,
		createSubscriptionWithStartDate: func(ctx context.Context, customerID string, amountCents int64, iv, desc, webhookURL string, startDate billing.ChargeDate) (billing.MollieSchedule, error) {
			amount, interval, start = amountCents, iv, startDate
			return billing.MollieSchedule{SubscriptionID: "sub_new", Status: "active", NextChargeOn: startDate, AmountCents: amountCents, Currency: "EUR"}, nil
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	router := newWebhookRouter(db)
	paid, paidPayments := renewalRetryMetric(t, metrics.RenewalRetryPaid), paymentCount(t, paymentKindRenewalRetry, "paid")

	if w := postWebhook(router, tryID); w.Code != http.StatusOK {
		t.Fatalf("paid try: code = %d (%s)", w.Code, w.Body.String())
	}
	wantStart := billing.AddIntervalDate(dueOn, "month")
	if mock.subCreateCount != 1 || amount != 2420 || interval != "1 month" || !start.Equal(wantStart) {
		t.Fatalf("subscriptions started %d: %d cents every %q from %s; want one, 2420 every \"1 month\" from %s (one interval after the renewal's day)",
			mock.subCreateCount, amount, interval, start, wantStart)
	}
	if len(mock.mandateSets) != 1 || mock.mandateSets[0] != "cst_wh/sub_new/mdt_renewal_card" {
		t.Errorf("mandates set: %v, want [cst_wh/sub_new/mdt_renewal_card]: the new subscription on the card the try was paid with", mock.mandateSets)
	}
	ob := mustBillingRow(t, db, orgID)
	if ob.SubscriptionStatus != billingstate.StatusActive || ob.PaymentFailedAt != nil {
		t.Errorf("status %q, failure %v; want active and cleared", ob.SubscriptionStatus, ob.PaymentFailedAt)
	}
	if ob.RenewalRetries != 0 || ob.RenewalRetryAt != nil || ob.RenewalRetryPaymentID != "" {
		t.Errorf("tries %d, %v, %q; want reset with the failure", ob.RenewalRetries, ob.RenewalRetryAt, ob.RenewalRetryPaymentID)
	}
	if ob.BillingSubscriptionID != "sub_new" || ob.BillingMandateID != "mdt_renewal_card" || !ob.NextChargeOn.Equal(wantStart) || ob.LastPaymentID != tryID {
		t.Errorf("subscription %q, mandate %q, next %s, last payment %q; want sub_new, mdt_renewal_card, %s, the try",
			ob.BillingSubscriptionID, ob.BillingMandateID, ob.NextChargeOn, ob.LastPaymentID, wantStart)
	}
	if ob.PlanID != "business" || ob.PageviewLimit != 100000 {
		t.Errorf("plan %q/%d, want business/100000 kept", ob.PlanID, ob.PageviewLimit)
	}
	mirror, err := db.GetInvoiceMirrorByPaymentID(ctx, tryID)
	if err != nil || mirror == nil {
		t.Fatalf("invoice: %v %v", mirror, err)
	}
	if mirror.TotalCents != 2420 || mirror.Status != "paid" || mirror.PeriodStart == nil || !mirror.PeriodStart.Equal(dueOn.StartOfDayUTC()) ||
		mirror.PeriodEnd == nil || !mirror.PeriodEnd.Equal(wantStart.StartOfDayUTC()) {
		t.Errorf("invoice %d %s for %v to %v; want 2420 paid for the renewal's period, %s to %s",
			mirror.TotalCents, mirror.Status, mirror.PeriodStart, mirror.PeriodEnd, dueOn, wantStart)
	}
	if sub, err := db.GetWebhookCreatedSubscription(ctx, tryID, billingstate.EventRenewalRetry); err != nil || sub != "sub_new" {
		t.Errorf("recorded created subscription = %q (%v), want sub_new", sub, err)
	}
	if got := renewalRetryMetric(t, metrics.RenewalRetryPaid) - paid; got != 1 {
		t.Errorf("paid counted %v, want 1", got)
	}
	if got := paymentCount(t, paymentKindRenewalRetry, "paid") - paidPayments; got != 1 {
		t.Errorf("renewal_retry payments counted %v, want 1", got)
	}
	if n := paymentFailedNotices(t, db, orgID); n != 0 {
		t.Errorf("payment-failed notices = %d, want none", n)
	}

	if w := postWebhook(router, tryID); w.Code != http.StatusOK {
		t.Fatalf("redelivery: code = %d", w.Code)
	}
	if mock.subCreateCount != 1 {
		t.Errorf("a duplicate delivery started another subscription: %d", mock.subCreateCount)
	}
}

// TestBillingWebhookRenewalRetry_PaidTryKeepsANewerCard: a card the team set in the checkout while a try was at Mollie
// (a plain card change then, since the try may still be paid; a direct debit is for days) is never taken back by that
// try. Paid after it, the try restores the plan on a new subscription pinned to the newer card, and the row keeps that
// card. The control, a team that stored nothing new since the try's claim, is TestBillingWebhookRenewalRetry_PaidTry
// RestoresThePlan: the new subscription is pinned to the mandate the try was paid on.
//
// MUTATION CHECK: pin to the mandate the try was paid on whatever the team stored since (openAmountMandateFor returning
// paidOn), and the new subscription is pinned to mdt_renewal_card and the row reads it.
func TestBillingWebhookRenewalRetry_PaidTryKeepsANewerCard(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	dueOn := billing.ChargeDateFromTime(time.Now().Add(-26 * time.Hour))
	seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, dueOn)
	markPastDue(t, db, orgID, 26*time.Hour)
	// The team's card when the try was claimed: the one its renewal was declined on.
	if _, err := db.GetDB().ExecContext(context.Background(), `UPDATE organization_billing SET billing_mandate_id = 'mdt_renewal_card'
		WHERE organization_id = $1`, orgID); err != nil {
		t.Fatalf("store the card: %v", err)
	}
	tryID, cardChange := "tr_try_newer_card_"+orgID, "tr_card_change_"+orgID
	seedRenewalTries(t, db, orgID, 1, nil, tryID)
	mock := &mockMollie{
		getPayment: payments(map[string]func(context.Context, string) (*mollie.Payment, error){
			tryID:      renewalTryPaymentClaimedWith(orgID, tryID, "paid", 1, dueOn, "mdt_renewal_card", "mdt_renewal_card", time.Now().Add(-time.Minute)),
			cardChange: mandateUpdatePayment(orgID, cardChange, "mdt_new_card"),
		}),
		getSubscription: endedSubscription,
		createSubscriptionWithStartDate: func(ctx context.Context, customerID string, amountCents int64, iv, desc, webhookURL string, startDate billing.ChargeDate) (billing.MollieSchedule, error) {
			return billing.MollieSchedule{SubscriptionID: "sub_new", Status: "active", NextChargeOn: startDate, AmountCents: amountCents, Currency: "EUR"}, nil
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	router := newWebhookRouter(db)

	// The card change while the try is at Mollie: its webhook stores the new card.
	if w := postWebhook(router, cardChange); w.Code != http.StatusOK {
		t.Fatalf("card change: code = %d (%s)", w.Code, w.Body.String())
	}
	if got := mustBillingRow(t, db, orgID).BillingMandateID; got != "mdt_new_card" {
		t.Fatalf("after the card change the row stores %q, want mdt_new_card", got)
	}
	// The try is paid after it, on the card the renewal was declined on.
	if w := postWebhook(router, tryID); w.Code != http.StatusOK {
		t.Fatalf("paid try: code = %d (%s)", w.Code, w.Body.String())
	}
	if mock.subCreateCount != 1 {
		t.Fatalf("subscriptions started = %d, want 1", mock.subCreateCount)
	}
	var pinned []string
	for _, set := range mock.mandateSets {
		if strings.HasPrefix(set, "cst_wh/sub_new/") {
			pinned = append(pinned, set)
		}
	}
	if len(pinned) != 1 || pinned[0] != "cst_wh/sub_new/mdt_new_card" {
		t.Errorf("the new subscription was pinned %v, want [cst_wh/sub_new/mdt_new_card]: the card set during the try", pinned)
	}
	ob := mustBillingRow(t, db, orgID)
	if ob.SubscriptionStatus != billingstate.StatusActive || ob.PaymentFailedAt != nil || ob.BillingSubscriptionID != "sub_new" || ob.LastPaymentID != tryID {
		t.Errorf("status %q, failure %v, subscription %q, last payment %q; want active on sub_new, the try booked",
			ob.SubscriptionStatus, ob.PaymentFailedAt, ob.BillingSubscriptionID, ob.LastPaymentID)
	}
	if ob.BillingMandateID != "mdt_new_card" {
		t.Errorf("the row stores %q, want mdt_new_card: a paid try never takes back a newer card", ob.BillingMandateID)
	}
}

// TestOpenAmountMandateFor (no database): the mandate a team's next renewals charge once its open amount is paid. The
// cure's is the card the checkout set up; a try's is the mandate it was paid on, unless the team stored another since
// the try was claimed (the try's metadata names the one it had then), which stays; a try that names none keeps a stored
// mandate other than its own (nothing tells a newer one from an older one).
//
// MUTATION CHECK: return paidOn for every try, and the two cases that keep the stored card fail; compare the stored
// mandate with paidOn instead of the one named at the claim, and the "unchanged since the claim" case keeps mdt_x.
func TestOpenAmountMandateFor(t *testing.T) {
	named := func(s string) *string { return &s }
	try := openAmountSettlement{renewalRetry: true}
	for _, tc := range []struct {
		name    string
		stored  string
		how     openAmountSettlement
		paidOn  string
		want    string
		comment string
	}{
		{"the cure", "mdt_old", openAmountSettlement{}, "mdt_cure", "mdt_cure", "the card the checkout set up"},
		{"a try, the team's card unchanged since the claim", "mdt_x",
			openAmountSettlement{renewalRetry: true, teamMandateAtClaim: named("mdt_x")}, "mdt_renewal_card", "mdt_renewal_card", "the mandate that paid"},
		{"a try, a newer card stored since the claim", "mdt_new_card",
			openAmountSettlement{renewalRetry: true, teamMandateAtClaim: named("mdt_renewal_card")}, "mdt_renewal_card", "mdt_new_card", "the newer card stays"},
		{"a try, a card stored since a claim that had none", "mdt_new_card",
			openAmountSettlement{renewalRetry: true, teamMandateAtClaim: named("")}, "mdt_renewal_card", "mdt_new_card", "the newer card stays"},
		{"a try, nothing stored", "", openAmountSettlement{renewalRetry: true, teamMandateAtClaim: named("")}, "mdt_renewal_card", "mdt_renewal_card", "the mandate that paid"},
		{"a try naming no mandate, another stored", "mdt_stored", try, "mdt_renewal_card", "mdt_stored", "the stored one stays"},
		{"a try naming no mandate, the same stored", "mdt_renewal_card", try, "mdt_renewal_card", "mdt_renewal_card", "the mandate that paid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ob := &database.OrganizationBilling{OrganizationID: "org-1", BillingMandateID: tc.stored}
			if got := openAmountMandateFor(ob, tc.how, tc.paidOn); got != tc.want {
				t.Errorf("mandate = %q, want %q (%s)", got, tc.want, tc.comment)
			}
		})
	}
}

// TestBillingWebhookRenewalRetry_FailedTriesThenGiveUp: the declined renewal tells the team once; each failed try
// schedules the next a day after its failure and tells nobody; the fifth ends the tries, nothing more is charged, the
// team stays past due, and still nobody is told: one dunning email for the whole failure.
//
// MUTATION CHECK: notify on a failed try (notifyPaymentFailed in handleRenewalRetryFailure), and the notices read 6.
func TestBillingWebhookRenewalRetry_FailedTriesThenGiveUp(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now()))
	cleanNotices(t, db, orgID)
	renewal := "tr_declined_" + orgID
	dueOn := billing.ChargeDateFromTime(time.Now())
	table := map[string]func(context.Context, string) (*mollie.Payment, error){
		renewal: failedRenewal(orgID, renewal, time.Now().Add(-time.Minute)),
	}
	failedAt := map[int]time.Time{}
	for try := 1; try <= billing.RenewalRetryLimit; try++ {
		id := fmt.Sprintf("tr_try%d_%s", try, orgID)
		failedAt[try] = time.Now().UTC().Truncate(time.Second).Add(-time.Duration(6-try) * time.Minute)
		table[id] = renewalTryPayment(orgID, id, "failed", try, dueOn, "mdt_renewal_card", failedAt[try])
	}
	billing.SetMollieClientForTest(&mockMollie{getPayment: payments(table), getSubscription: endedSubscription})
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	router := newWebhookRouter(db)
	givenUp, scheduled := renewalRetryMetric(t, metrics.RenewalRetryGivenUp), renewalRetryMetric(t, metrics.RenewalRetryScheduled)

	if w := postWebhook(router, renewal); w.Code != http.StatusOK {
		t.Fatalf("declined renewal: code = %d (%s)", w.Code, w.Body.String())
	}
	failure := *mustBillingRow(t, db, orgID).PaymentFailedAt
	for try := 1; try <= billing.RenewalRetryLimit; try++ {
		id := fmt.Sprintf("tr_try%d_%s", try, orgID)
		// The billing pass made try n: claimed, then its payment recorded.
		seedRenewalTries(t, db, orgID, try, nil, id)
		if w := postWebhook(router, id); w.Code != http.StatusOK {
			t.Fatalf("try %d failed: code = %d (%s)", try, w.Code, w.Body.String())
		}
		ob := mustBillingRow(t, db, orgID)
		if ob.SubscriptionStatus != billingstate.StatusPastDue || ob.PaymentFailedAt == nil || !ob.PaymentFailedAt.Equal(failure) {
			t.Fatalf("after try %d: status %q, failure %v; want past due with the first failure", try, ob.SubscriptionStatus, ob.PaymentFailedAt)
		}
		if try < billing.RenewalRetryLimit {
			if ob.RenewalRetries != try || ob.RenewalRetryPaymentID != "" || ob.RenewalRetryAt == nil || !ob.RenewalRetryAt.Equal(failedAt[try].Add(24*time.Hour)) {
				t.Errorf("after try %d: %d, %q, next %v; want %d, none in flight, a day after the failure", try, ob.RenewalRetries, ob.RenewalRetryPaymentID, ob.RenewalRetryAt, try)
			}
		} else if ob.RenewalRetries != billing.RenewalRetryLimit || ob.RenewalRetryAt != nil || ob.RenewalRetryPaymentID != "" {
			t.Errorf("after the last try: %d, %v, %q; want the tries over", ob.RenewalRetries, ob.RenewalRetryAt, ob.RenewalRetryPaymentID)
		}
		if done, err := db.HasCompletedClaim(ctx, id); err != nil || !done {
			t.Errorf("claim of try %d completed = %v (%v), want true", try, done, err)
		}
	}
	if n := paymentFailedNotices(t, db, orgID); n != 1 {
		t.Errorf("payment-failed notices = %d, want 1: the declined renewal's, none for a try", n)
	}
	if got := renewalRetryMetric(t, metrics.RenewalRetryGivenUp) - givenUp; got != 1 {
		t.Errorf("given_up counted %v, want 1", got)
	}
	// The declined renewal scheduled the first try, and tries 1 to 4 each the next.
	if got := renewalRetryMetric(t, metrics.RenewalRetryScheduled) - scheduled; got != 5 {
		t.Errorf("scheduled counted %v, want 5", got)
	}
}

// TestBillingWebhookRenewalRetry_AFailureTheTeamDoesNotWaitOnChangesNothing: a failed try that is not the one the team
// waits on (another payment is, or the failure is over) changes nothing, tells nobody, and completes its claim.
func TestBillingWebhookRenewalRetry_AFailureTheTeamDoesNotWaitOnChangesNothing(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		active bool
	}{{"another try is in flight", false}, {"the team paid meanwhile", true}} {
		t.Run(tc.name, func(t *testing.T) {
			orgID := webhookOrgID(t)
			seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now()))
			cleanNotices(t, db, orgID)
			if !tc.active {
				markPastDue(t, db, orgID, 30*time.Hour)
				seedRenewalTries(t, db, orgID, 2, nil, "tr_other_"+orgID)
			}
			tryID := "tr_stale_" + orgID
			billing.SetMollieClientForTest(&mockMollie{getPayment: renewalTryPayment(orgID, tryID, "failed", 2, billing.ChargeDateFromTime(time.Now()), "mdt_x", time.Now().Add(-time.Minute))})
			t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

			if w := postWebhook(newWebhookRouter(db), tryID); w.Code != http.StatusOK {
				t.Fatalf("code = %d (%s)", w.Code, w.Body.String())
			}
			ob := mustBillingRow(t, db, orgID)
			if !tc.active && (ob.RenewalRetries != 2 || ob.RenewalRetryPaymentID != "tr_other_"+orgID || ob.RenewalRetryAt != nil) {
				t.Errorf("tries %d, %q, %v; want them as they were", ob.RenewalRetries, ob.RenewalRetryPaymentID, ob.RenewalRetryAt)
			}
			if tc.active && (ob.SubscriptionStatus != billingstate.StatusActive || billing.RenewalRetriesJoined(ob)) {
				t.Errorf("status %q, tries %d/%v; want the active team untouched", ob.SubscriptionStatus, ob.RenewalRetries, ob.RenewalRetryAt)
			}
			if done, err := db.HasCompletedClaim(ctx, tryID); err != nil || !done {
				t.Errorf("claim completed = %v (%v), want true", done, err)
			}
			if n := paymentFailedNotices(t, db, orgID); n != 0 {
				t.Errorf("payment-failed notices = %d, want none", n)
			}
		})
	}
}

// TestBillingWebhookRenewalRetry_PaidAfterTheFailureEndedIsBookedAndAlerts: a try paid after the team stopped being past
// due (it paid at a card change meanwhile) revives nothing: the money is booked and the divergence counted, for a person
// to refund it, as for the cure.
func TestBillingWebhookRenewalRetry_PaidAfterTheFailureEndedIsBookedAndAlerts(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(time.Now().Add(29*24*time.Hour)))
	tryID := "tr_try_late_" + orgID
	mock := &mockMollie{
		getPayment:      renewalTryPayment(orgID, tryID, "paid", 2, billing.ChargeDateFromTime(time.Now().Add(-48*time.Hour)), "mdt_x", time.Now().Add(-time.Minute)),
		getSubscription: subscriptionCharging(2420, billing.ChargeDateFromTime(time.Now().Add(29*24*time.Hour))),
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	diverged := divergenceCount(t)

	if w := postWebhook(newWebhookRouter(db), tryID); w.Code != http.StatusOK {
		t.Fatalf("code = %d (%s)", w.Code, w.Body.String())
	}
	ob := mustBillingRow(t, db, orgID)
	if ob.SubscriptionStatus != billingstate.StatusActive || ob.PaymentFailedAt != nil || ob.LastPaymentID == tryID {
		t.Errorf("status %q, failure %v, last payment %q: the active team's row must not move", ob.SubscriptionStatus, ob.PaymentFailedAt, ob.LastPaymentID)
	}
	if mock.subCreateCount != 0 {
		t.Errorf("started %d subscriptions for a team with nothing open", mock.subCreateCount)
	}
	if mirror, err := db.GetInvoiceMirrorByPaymentID(ctx, tryID); err != nil || mirror == nil || mirror.TotalCents != 2420 {
		t.Errorf("the captured money must be booked: %+v %v", mirror, err)
	}
	if got := divergenceCount(t) - diverged; got != 1 {
		t.Errorf("divergence counted %v, want 1", got)
	}
}

// billingLockHeld reports whether another session holds orgID's billing lock: it tries to take the lock itself with a
// short deadline. A lock held elsewhere keeps it waiting until the deadline cancels the wait; a free one is taken and
// given back at once.
func billingLockHeld(t *testing.T, db *database.Client, orgID string) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	err := db.WithBillingLock(ctx, orgID, func(context.Context) error { return nil })
	if err != nil && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("billing lock probe: %v", err)
	}
	return err != nil
}

// TestBillingUpdatePaymentMethod_ATryInFlightTakesNoAmount: while one of Pulse's tries of the failed renewal is at
// Mollie (its payment named) or may be (a claim the billing pass has not named a payment for, in its lease or after it),
// the card-change checkout is a plain card change with no amount: the try can still be paid, and the open amount asked
// for as well could be taken twice. A try only scheduled leaves the checkout asking for the open amount. Every checkout
// is created under the team's billing lock, the lock the billing pass holds from its claim to its record.
//
// MUTATION CHECK: drop the RenewalTryInFlight check from UpdatePaymentMethodHandler, and the three in-flight cases ask
// for 2420; drop the WithBillingLock around it, and the probe takes the lock while the checkout is created.
func TestBillingUpdatePaymentMethod_ATryInFlightTakesNoAmount(t *testing.T) {
	db := webhookTestDB(t)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	now := time.Now().UTC().Truncate(time.Second)
	at := func(d time.Duration) *time.Time { v := now.Add(d); return &v }
	for _, tc := range []struct {
		name      string
		retries   int
		retryAt   *time.Time
		paymentID string
		claimedAt *time.Time
		wantCents int64
		wantType  string
	}{
		{"a try at Mollie", 1, nil, "tr_try_pending", nil, 0, "mandate_update"},
		{"a claim in its lease, no payment named", 1, at(50 * time.Minute), "", at(-10 * time.Minute), 0, "mandate_update"},
		{"a claim after its lease, no payment named", 1, at(-time.Hour), "", at(-2 * time.Hour), 0, "mandate_update"},
		{"the next try scheduled within the hour", 1, at(30 * time.Minute), "", nil, 2420, billing.PaymentTypeDunningCure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orgID := webhookOrgID(t)
			seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(now.Add(-26*time.Hour)))
			markPastDue(t, db, orgID, 26*time.Hour)
			if _, err := db.GetDB().ExecContext(context.Background(), `
				UPDATE organization_billing
				   SET renewal_retries = $2, renewal_retry_at = $3, renewal_retry_payment_id = $4, renewal_retry_claimed_at = $5
				 WHERE organization_id = $1`, orgID, tc.retries, tc.retryAt, tc.paymentID, tc.claimedAt); err != nil {
				t.Fatalf("seed tries: %v", err)
			}
			var lockedAtCheckout bool
			mock := &mockMollie{getSubscription: endedSubscription}
			mock.onFirstPayment = func() { lockedAtCheckout = billingLockHeld(t, db, orgID) }
			billing.SetMollieClientForTest(mock)

			if w := postUpdatePaymentMethod(db, orgID); w.Code != http.StatusOK {
				t.Fatalf("code = %d, want 200 (body %s)", w.Code, w.Body.String())
			}
			if mock.firstPaymentCount != 1 {
				t.Fatalf("checkouts created = %d, want 1", mock.firstPaymentCount)
			}
			if mock.firstPaymentAmountCents != tc.wantCents || mock.firstPaymentMetadata["type"] != tc.wantType {
				t.Errorf("checkout asks %d cents as %q, want %d as %q", mock.firstPaymentAmountCents, mock.firstPaymentMetadata["type"], tc.wantCents, tc.wantType)
			}
			if !lockedAtCheckout {
				t.Error("the checkout was created outside the team's billing lock")
			}
			if billingLockHeld(t, db, orgID) {
				t.Error("the billing lock is still held after the handler answered")
			}
		})
	}
}

// TestBillingUpdatePaymentMethod_ACancellingTeamIsAskedNoAmount: a past-due team that chose to cancel at the period's
// end is leaving, so its card-change checkout is a plain card change with no amount, whether or not Mollie has ended its
// subscription: paying the open amount would restore nothing and only be refunded. The team that is not cancelling,
// with the same failure, is asked for its open amount (the control).
//
// MUTATION CHECK: drop the CancelAtPeriodEnd check from cardChangeCheckoutFor, and the cancelling cases ask for 2420.
func TestBillingUpdatePaymentMethod_ACancellingTeamIsAskedNoAmount(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	for _, tc := range []struct {
		name       string
		cancelling bool
		sched      func(context.Context, string, string) (billing.MollieSchedule, error)
		wantCents  int64
		wantType   string
	}{
		{"cancelling, Mollie's subscription ended", true, endedSubscription, 0, "mandate_update"},
		{"cancelling, Mollie's subscription live", true, subscriptionCharging(2420, billing.ChargeDateFromTime(time.Now().Add(4*24*time.Hour))), 0, "mandate_update"},
		{"not cancelling (the control)", false, endedSubscription, 2420, billing.PaymentTypeDunningCure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orgID := webhookOrgID(t)
			dueOn := billing.ChargeDateFromTime(time.Now().Add(-26 * time.Hour))
			seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, dueOn)
			markPastDue(t, db, orgID, 26*time.Hour)
			if tc.cancelling {
				if err := db.ApplyCancelAtPeriodEnd(ctx, orgID, dueOn.StartOfDayUTC()); err != nil {
					t.Fatalf("cancel at the period's end: %v", err)
				}
			}
			mock := &mockMollie{getSubscription: tc.sched}
			billing.SetMollieClientForTest(mock)

			if w := postUpdatePaymentMethod(db, orgID); w.Code != http.StatusOK {
				t.Fatalf("code = %d, want 200 (body %s)", w.Code, w.Body.String())
			}
			if mock.firstPaymentCount != 1 {
				t.Fatalf("checkouts created = %d, want 1", mock.firstPaymentCount)
			}
			if mock.firstPaymentAmountCents != tc.wantCents || mock.firstPaymentMetadata["type"] != tc.wantType {
				t.Errorf("checkout asks %d cents as %q, want %d as %q", mock.firstPaymentAmountCents, mock.firstPaymentMetadata["type"], tc.wantCents, tc.wantType)
			}
		})
	}
}

// TestCardChangeCheckoutForACancellingTeam (no database): a team that chose to cancel at the period's end is never asked
// for its open amount, past due or not, decided without asking Mollie; the same past-due team not cancelling is.
//
// MUTATION CHECK: drop the CancelAtPeriodEnd check from cardChangeCheckoutFor, and the past-due cancelling case asks for
// 2420.
func TestCardChangeCheckoutForACancellingTeam(t *testing.T) {
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	failedAt := time.Now().UTC().Add(-26 * time.Hour)
	team := func(status string, cancelling bool) *database.OrganizationBilling {
		ob := &database.OrganizationBilling{OrganizationID: "org-1", BillingCustomerID: "cst_wh", BillingSubscriptionID: "sub_wh",
			PlanID: "business", BillingInterval: "month", SubscriptionStatus: status, CancelAtPeriodEnd: cancelling}
		if status == billingstate.StatusPastDue {
			ob.PaymentFailedAt = &failedAt
		}
		return ob
	}
	for _, tc := range []struct {
		name       string
		ob         *database.OrganizationBilling
		wantCents  int64
		wantType   string
		asksMollie bool
	}{
		{"past due and cancelling", team(billingstate.StatusPastDue, true), 0, "mandate_update", false},
		{"active and cancelling", team(billingstate.StatusActive, true), 0, "mandate_update", false},
		{"past due, not cancelling", team(billingstate.StatusPastDue, false), 2420, billing.PaymentTypeDunningCure, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			billing.SetMollieClientForTest(&mockMollie{getSubscription: func(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
				reads++
				return endedSubscription(ctx, customerID, subscriptionID)
			}})
			got, err := cardChangeCheckoutFor(context.Background(), tc.ob)
			if err != nil {
				t.Fatalf("checkout: %v", err)
			}
			if got.amountCents != tc.wantCents || got.paymentType != tc.wantType {
				t.Errorf("checkout asks %d cents as %q, want %d as %q", got.amountCents, got.paymentType, tc.wantCents, tc.wantType)
			}
			if asked := reads > 0; asked != tc.asksMollie {
				t.Errorf("asked Mollie for the subscription = %v, want %v", asked, tc.asksMollie)
			}
		})
	}
}

// TestBillingWebhookRenewalRetry_PaidForACancellingTeamStartsNothing: a try paid after its team chose to cancel at the
// period's end (the try was at Mollie when the team cancelled) starts no subscription, moves none and restores nothing:
// the team is leaving, and a new subscription would charge it again a period later on the free plan. The money is
// booked, the claim completed and the divergence alerted, for a refund. That holds whether Mollie's subscription has
// ended or, the cancel not having reached it, is still live.
//
// MUTATION CHECK: drop the CancelAtPeriodEnd branch from settleOpenAmount, and the ended case starts a subscription and
// the live one moves it; drop the cancel condition from ApplyDunningCure, and the team reads active.
func TestBillingWebhookRenewalRetry_PaidForACancellingTeamStartsNothing(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		sched func(context.Context, string, string) (billing.MollieSchedule, error)
	}{
		{"Mollie's subscription ended", endedSubscription},
		{"Mollie's subscription still live", subscriptionCharging(2420, billing.ChargeDateFromTime(time.Now().Add(4*24*time.Hour)))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orgID := webhookOrgID(t)
			dueOn := billing.ChargeDateFromTime(time.Now().Add(-26 * time.Hour))
			seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, dueOn)
			markPastDue(t, db, orgID, 26*time.Hour)
			if err := db.ApplyCancelAtPeriodEnd(ctx, orgID, dueOn.StartOfDayUTC()); err != nil {
				t.Fatalf("cancel at the period's end: %v", err)
			}
			tryID := "tr_try_leaving_" + orgID
			mock := &mockMollie{
				getPayment:      renewalTryPayment(orgID, tryID, "paid", 1, dueOn, "mdt_renewal_card", time.Now().Add(-time.Minute)),
				getSubscription: tc.sched,
			}
			billing.SetMollieClientForTest(mock)
			t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
			diverged, paid := divergenceCount(t), renewalRetryMetric(t, metrics.RenewalRetryPaid)

			if w := postWebhook(newWebhookRouter(db), tryID); w.Code != http.StatusOK {
				t.Fatalf("code = %d (%s)", w.Code, w.Body.String())
			}
			if mock.subCreateCount != 0 || len(mock.mandateSets) != 0 {
				t.Errorf("subscriptions started %d, moved %v; want none for a team that is leaving", mock.subCreateCount, mock.mandateSets)
			}
			ob := mustBillingRow(t, db, orgID)
			if ob.SubscriptionStatus != billingstate.StatusPastDue || !ob.CancelAtPeriodEnd || ob.PaymentFailedAt == nil ||
				ob.BillingSubscriptionID != "sub_wh" || ob.LastPaymentID == tryID {
				t.Errorf("status %q, cancelling %v, failure %v, subscription %q, last payment %q: nothing may be restored",
					ob.SubscriptionStatus, ob.CancelAtPeriodEnd, ob.PaymentFailedAt, ob.BillingSubscriptionID, ob.LastPaymentID)
			}
			if mirror, err := db.GetInvoiceMirrorByPaymentID(ctx, tryID); err != nil || mirror == nil || mirror.TotalCents != 2420 {
				t.Errorf("the captured money must be booked: %+v %v", mirror, err)
			}
			if done, err := db.HasCompletedClaim(ctx, tryID); err != nil || !done {
				t.Errorf("claim completed = %v (%v), want true", done, err)
			}
			if got := divergenceCount(t) - diverged; got != 1 {
				t.Errorf("divergence counted %v, want 1 (the alert for a refund)", got)
			}
			if got := renewalRetryMetric(t, metrics.RenewalRetryPaid) - paid; got != 0 {
				t.Errorf("paid counted %v, want none: nothing was restored", got)
			}
		})
	}
}

// TestCardChangeCheckoutForATryInFlight (no database): the card-change checkout asks a past-due team for its open
// amount, except while one of Pulse's tries of the failed renewal is at Mollie or may be (its payment named, or a claim
// open, in its lease or after it): then it is a plain card change with no amount, decided without asking Mollie. A try
// only scheduled, even within the hour, leaves the open amount asked for.
//
// MUTATION CHECK: drop the RenewalTryInFlight check from cardChangeCheckoutFor, and the three in-flight cases ask for
// 2420.
func TestCardChangeCheckoutForATryInFlight(t *testing.T) {
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	now := time.Now().UTC()
	at := func(d time.Duration) *time.Time { v := now.Add(d); return &v }
	team := func(f func(*database.OrganizationBilling)) *database.OrganizationBilling {
		ob := &database.OrganizationBilling{OrganizationID: "org-1", BillingCustomerID: "cst_wh", BillingSubscriptionID: "sub_wh",
			PlanID: "business", BillingInterval: "month", SubscriptionStatus: billingstate.StatusPastDue, PaymentFailedAt: at(-26 * time.Hour)}
		if f != nil {
			f(ob)
		}
		return ob
	}
	for _, tc := range []struct {
		name       string
		ob         *database.OrganizationBilling
		wantCents  int64
		wantType   string
		asksMollie bool
	}{
		{"a try at Mollie", team(func(ob *database.OrganizationBilling) { ob.RenewalRetries, ob.RenewalRetryPaymentID = 1, "tr_try" }), 0, "mandate_update", false},
		{"a claim in its lease", team(func(ob *database.OrganizationBilling) {
			ob.RenewalRetries, ob.RenewalRetryAt, ob.RenewalRetryClaimedAt = 1, at(50*time.Minute), at(-10*time.Minute)
		}), 0, "mandate_update", false},
		{"a claim after its lease", team(func(ob *database.OrganizationBilling) {
			ob.RenewalRetries, ob.RenewalRetryAt, ob.RenewalRetryClaimedAt = 1, at(-time.Hour), at(-2*time.Hour)
		}), 0, "mandate_update", false},
		{"the next try scheduled within the hour", team(func(ob *database.OrganizationBilling) {
			ob.RenewalRetries, ob.RenewalRetryAt = 1, at(30*time.Minute)
		}), 2420, billing.PaymentTypeDunningCure, true},
		{"past due, not on the tries", team(nil), 2420, billing.PaymentTypeDunningCure, true},
		{"active", team(func(ob *database.OrganizationBilling) {
			ob.SubscriptionStatus, ob.PaymentFailedAt = billingstate.StatusActive, nil
		}), 0, "mandate_update", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			billing.SetMollieClientForTest(&mockMollie{getSubscription: func(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
				reads++
				return endedSubscription(ctx, customerID, subscriptionID)
			}})
			got, err := cardChangeCheckoutFor(context.Background(), tc.ob)
			if err != nil {
				t.Fatalf("checkout: %v", err)
			}
			if got.amountCents != tc.wantCents || got.paymentType != tc.wantType {
				t.Errorf("checkout asks %d cents as %q, want %d as %q", got.amountCents, got.paymentType, tc.wantCents, tc.wantType)
			}
			if asked := reads > 0; asked != tc.asksMollie {
				t.Errorf("asked Mollie for the subscription = %v, want %v", asked, tc.asksMollie)
			}
		})
	}
}

// TestOpenAmountSubscriptionStepFor (no database): a paid open amount (a try, or the checkout's) starts a new
// subscription only for a team still past due whose subscription Mollie ended, points a live one at the payment's
// mandate otherwise, and for a team that chose to cancel at the period's end does neither: it is leaving.
//
// MUTATION CHECK: drop the CancelAtPeriodEnd case, and the cancelling team whose subscription ended gets a new one while
// the one whose subscription is live has it moved.
func TestOpenAmountSubscriptionStepFor(t *testing.T) {
	ended := billing.MollieSchedule{SubscriptionID: "sub_wh", Status: "canceled"}
	live := billing.MollieSchedule{SubscriptionID: "sub_wh", Status: "active"}
	row := func(status string, cancelling bool, subscriptionID string) *database.OrganizationBilling {
		return &database.OrganizationBilling{OrganizationID: "org-1", BillingSubscriptionID: subscriptionID, SubscriptionStatus: status, CancelAtPeriodEnd: cancelling}
	}
	for _, tc := range []struct {
		name  string
		ob    *database.OrganizationBilling
		sched billing.MollieSchedule
		want  openAmountSubscriptionStep
	}{
		{"past due, Mollie ended it", row(billingstate.StatusPastDue, false, "sub_wh"), ended, openAmountReplaceSubscription},
		{"past due, still live", row(billingstate.StatusPastDue, false, "sub_wh"), live, openAmountPointSubscription},
		{"past due and cancelling, Mollie ended it", row(billingstate.StatusPastDue, true, "sub_wh"), ended, openAmountLeaveSubscription},
		{"past due and cancelling, still live", row(billingstate.StatusPastDue, true, "sub_wh"), live, openAmountLeaveSubscription},
		{"active and cancelling", row(billingstate.StatusActive, true, "sub_wh"), live, openAmountLeaveSubscription},
		{"moved to the free plan", row(billingstate.StatusCanceled, false, "sub_wh"), ended, openAmountPointSubscription},
		{"past due with no subscription", row(billingstate.StatusPastDue, false, ""), ended, openAmountPointSubscription},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := openAmountSubscriptionStepFor(tc.ob, tc.sched); got != tc.want {
				t.Errorf("step = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestOpenAmountUnrestoredAlert (no database): an open amount paid with nothing to restore raises the same critical
// billing alert whatever the reason, worded for it: a team no longer past due (refund it, or reinstate the plan by
// hand) or a team cancelling at the period's end (no subscription started: refund it).
//
// MUTATION CHECK: word the cancelling team's alert as the not-past-due one, and its case fails.
func TestOpenAmountUnrestoredAlert(t *testing.T) {
	paidAt := time.Date(2026, time.December, 9, 4, 36, 0, 0, time.UTC)
	try := openAmountSettlement{paidKind: "Renewal try", unpaidWhat: "One of Pulse's tries of a failed renewal was paid"}
	for _, tc := range []struct {
		name         string
		ob           *database.OrganizationBilling
		title        string
		detailsHas   []string
		detailsLacks string
	}{
		{"no longer past due", &database.OrganizationBilling{OrganizationID: "org-1", SubscriptionStatus: billingstate.StatusActive},
			"Renewal try paid while nothing was past due",
			[]string{"Org: org-1\nPayment: tr_try (paid 2026-12-09T04:36:00Z)\nStatus when paid: active", "no longer past due", "refund the payment, or reinstate the plan by hand"},
			"cancel"},
		{"cancelling at the period's end", &database.OrganizationBilling{OrganizationID: "org-1", SubscriptionStatus: billingstate.StatusPastDue, CancelAtPeriodEnd: true},
			"Renewal try paid by a team cancelling at the period's end",
			[]string{"Status when paid: past_due", "chosen to cancel at the end of its period, so no subscription was started", "booked: refund the payment."},
			"reinstate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := openAmountUnrestoredAlert(try, tc.ob, "tr_try", paidAt)
			if a.Type != alerts.BillingWebhookFailed || a.Severity != alerts.Critical || a.Title != tc.title {
				t.Errorf("alert %s/%s %q, want %s/%s %q", a.Type, a.Severity, a.Title, alerts.BillingWebhookFailed, alerts.Critical, tc.title)
			}
			for _, want := range tc.detailsHas {
				if !strings.Contains(a.Details, want) {
					t.Errorf("details %q lack %q", a.Details, want)
				}
			}
			if strings.Contains(a.Details, tc.detailsLacks) {
				t.Errorf("details %q say %q", a.Details, tc.detailsLacks)
			}
		})
	}
}
