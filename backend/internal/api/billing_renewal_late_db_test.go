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

// The meter after a late payment of the team's own subscription (design
// an internal note, change 4, ruled 11-12-2026: every paid charge, the renewal day
// kept), end to end through the payment webhook against Postgres (TEST_DATABASE_URL; named *Billing*, so CI's
// `-run 'Billing'` runs them). The ruled example again: the renewal due 8 December failed at 04:35:29 UTC (Mollie made
// the charge at 04:35:25, keepDayRenewalAt), and a retry of Mollie's of it is paid on 11 December.

var lateRetryPaidAt = time.Date(2026, time.December, 11, 7, 2, 10, 0, time.UTC)

// subscriptionPayment is a paid charge of the team's subscription as Mollie returns it (handleRenewal's path): made at
// createdAt on mdt_saved, paid at paidAt.
func subscriptionPayment(orgID, paymentID, subscriptionID string, createdAt, paidAt time.Time) func(context.Context, string) (*mollie.Payment, error) {
	return func(ctx context.Context, id string) (*mollie.Payment, error) {
		p := &mollie.Payment{ID: paymentID, Status: "paid", Amount: &mollie.Amount{Currency: "EUR", Value: "24.20"},
			Metadata: map[string]interface{}{"org_id": orgID}}
		p.SubscriptionID, p.CustomerID, p.MandateID, p.SequenceType = subscriptionID, "cst_wh", "mdt_saved", mollie.RecurringSequence
		created, paid := createdAt, paidAt
		p.CreatedAt, p.PaidAt = &created, &paid
		return p, nil
	}
}

// failedRenewalListed is Mollie's list of the customer's payments: the renewal of 8 December, failed.
func failedRenewalListed(method string) func(context.Context, string, time.Time) ([]billing.MolliePaymentSummary, error) {
	return func(context.Context, string, time.Time) ([]billing.MolliePaymentSummary, error) {
		return []billing.MolliePaymentSummary{{ID: "tr_renewal", Status: "failed", SubscriptionID: "sub_wh", MandateID: "mdt_saved",
			Method: method, CreatedAt: keepDayRenewalAt, Metadata: map[string]string{}}}, nil
	}
}

// TestBillingWebhookRenewal_AMollieRetryPaidLateCountsFromTheRenewal: a retry of Mollie's paid three days after the
// renewal failed starts the month's meter where the renewal fell due (the failure's instant on the renewal's day for a
// card; the start of the renewal's day for a direct debit refused the next day), as the cure does (R244), and dates the
// paid period from the renewal's day. Mollie documents that the paid retry moves the next charge to the payment plus a
// month: the subscription is then replaced so the team keeps 8 January (cancelled first, one new subscription, pinned to
// the mandate that paid), and a replayed webhook starts no second one. When Mollie keeps the day itself, nothing is
// replaced.
//
// MUTATION CHECK: pass no UsageAnchorAt from handleRenewal, and every case counts from 11 Dec 07:02:10; skip
// keepRenewalDay, and the moved case keeps 11 January.
func TestBillingWebhookRenewal_AMollieRetryPaidLateCountsFromTheRenewal(t *testing.T) {
	db := webhookTestDB(t)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	jan8, jan11 := billing.NewChargeDate(2027, time.January, 8), billing.NewChargeDate(2027, time.January, 11)
	dayStart := time.Date(2026, time.December, 8, 0, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name       string
		failedAt   time.Time
		method     string
		mollieNext billing.ChargeDate // the next charge Mollie states after the paid retry
		wantAnchor time.Time
		wantNew    bool
	}{
		{"a card, Mollie moved the day", keepDayFailedAt, "creditcard", jan11, keepDayFailedAt, true},
		{"a card, Mollie kept the day", keepDayFailedAt, "creditcard", jan8, keepDayFailedAt, false},
		{"a direct debit refused the next day", time.Date(2026, time.December, 9, 10, 0, 0, 0, time.UTC), "directdebit", jan11, dayStart, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orgID := webhookOrgID(t)
			seedKeepDayTeam(t, db, orgID, tc.failedAt)
			paymentID := "tr_mollie_retry_" + orgID
			cancelled := []string{}
			mock := &mockMollie{
				getSubscription: func(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
					return billing.MollieSchedule{SubscriptionID: subscriptionID, Status: "active", NextChargeOn: tc.mollieNext, AmountCents: 2420, Currency: "EUR"}, nil
				},
				cancelSubscription: func(_ context.Context, _, subscriptionID string) error {
					cancelled = append(cancelled, subscriptionID)
					return nil
				},
				createSubscriptionWithStartDate: startsSubscription,
				listCustomerPayments:            failedRenewalListed(tc.method),
				getPayment:                      subscriptionPayment(orgID, paymentID, "sub_wh", lateRetryPaidAt.Add(-2*time.Minute), lateRetryPaidAt),
			}
			billing.SetMollieClientForTest(mock)
			if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
				t.Fatalf("code = %d (%s)", w.Code, w.Body.String())
			}
			ob := mustBillingRow(t, db, orgID)
			if ob.SubscriptionStatus != billingstate.StatusActive || ob.PaymentFailedAt != nil {
				t.Fatalf("status %s, failure %v; want the renewal booked", ob.SubscriptionStatus, ob.PaymentFailedAt)
			}
			if ob.UsageAnchorAt == nil || !ob.UsageAnchorAt.Equal(tc.wantAnchor) {
				t.Errorf("the meter counts from %v, want %v", ob.UsageAnchorAt, tc.wantAnchor)
			}
			if start, _ := meterWindow(ob, lateRetryPaidAt); !start.Equal(tc.wantAnchor) {
				t.Errorf("the month starts %v, want %v: the events from the renewal to the payment are in it", start, tc.wantAnchor)
			}
			if got := invoicePeriodStart(t, db, paymentID); !got.Equal(dayStart) {
				t.Errorf("the paid period starts %v, want the renewal's day %v", got, dayStart)
			}
			if tc.wantNew {
				if len(cancelled) != 1 || cancelled[0] != "sub_wh" || mock.subCreateCount != 1 || !mock.proposedStart.Equal(jan8) {
					t.Errorf("cancelled %v, %d new subscription(s) from %s; want sub_wh ended and one starting 8 January", cancelled,
						mock.subCreateCount, mock.proposedStart)
				}
				if ob.BillingSubscriptionID != "sub_new" || !ob.NextChargeOn.Equal(jan8) {
					t.Errorf("subscription %q next %s, want sub_new on 8 January", ob.BillingSubscriptionID, ob.NextChargeOn)
				}
			} else if len(cancelled) != 0 || mock.subCreateCount != 0 || ob.BillingSubscriptionID != "sub_wh" || !ob.NextChargeOn.Equal(jan8) {
				t.Errorf("cancelled %v, %d new, subscription %q next %s; want nothing replaced and 8 January kept",
					cancelled, mock.subCreateCount, ob.BillingSubscriptionID, ob.NextChargeOn)
			}
			if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK || mock.subCreateCount > 1 {
				t.Errorf("the replay: code %d, %d new subscriptions; want 200 and no second one", w.Code, mock.subCreateCount)
			}
		})
	}
}

// TestBillingWebhookRenewal_EveryPaidChargeCountsFromItsCharge (ruled: every paid charge): a team that is not past due
// counts its month from the charge's own creation at Mollie when that is earlier than the payment: a direct debit
// marked paid two days after its charge day keeps those two days, a card is seconds apart. A charge made a month or
// more before its payment, or none stated, leaves the meter on the payment. The paid period stays dated from the
// payment and nothing is replaced.
//
// MUTATION CHECK: drop the createdAt rule from renewalPaidLate, and the direct debit counts from 10 Dec; drop the
// month guard from billing.RenewalUsageAnchor, and the old charge's anchor is kept.
func TestBillingWebhookRenewal_EveryPaidChargeCountsFromItsCharge(t *testing.T) {
	db := webhookTestDB(t)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	paidAt := time.Date(2026, time.December, 10, 9, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name       string
		createdAt  time.Time
		wantAnchor *time.Time
	}{
		{"a direct debit paid two days after its charge", keepDayRenewalAt, &keepDayRenewalAt},
		{"a card, seconds apart", paidAt.Add(-3 * time.Second), ptrTime(paidAt.Add(-3 * time.Second))},
		{"a charge more than a month before its payment", paidAt.AddDate(0, -1, -2), nil},
		{"a charge after its payment", paidAt.Add(time.Minute), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orgID := webhookOrgID(t)
			seedWebhookBilling(t, db, orgID, "business", billingstate.StatusActive, 100000, billing.ChargeDateFromTime(keepDayRenewalAt))
			paymentID := "tr_ontime_" + orgID
			mock := &mockMollie{
				getSubscription: func(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
					return billing.MollieSchedule{SubscriptionID: subscriptionID, Status: "active", NextChargeOn: billing.NewChargeDate(2027, time.January, 8),
						AmountCents: 2420, Currency: "EUR"}, nil
				},
				getPayment: subscriptionPayment(orgID, paymentID, "sub_wh", tc.createdAt, paidAt),
			}
			billing.SetMollieClientForTest(mock)
			if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
				t.Fatalf("code = %d (%s)", w.Code, w.Body.String())
			}
			ob := mustBillingRow(t, db, orgID)
			if !sameInstantPtr(ob.UsageAnchorAt, tc.wantAnchor) {
				t.Errorf("the meter's anchor %v, want %v", ob.UsageAnchorAt, tc.wantAnchor)
			}
			want := paidAt
			if tc.wantAnchor != nil {
				want = *tc.wantAnchor
			}
			if start, _ := meterWindow(ob, paidAt.Add(time.Hour)); !start.Equal(want) {
				t.Errorf("the month starts %v, want %v", start, want)
			}
			if got := invoicePeriodStart(t, db, paymentID); !got.Equal(paidAt) {
				t.Errorf("the paid period starts %v, want the payment %v", got, paidAt)
			}
			if mock.subCreateCount != 0 || ob.BillingSubscriptionID != "sub_wh" {
				t.Errorf("%d new subscriptions, subscription %q; want nothing replaced", mock.subCreateCount, ob.BillingSubscriptionID)
			}
		})
	}
}

// TestBillingWebhookFailures_RecordTheEndOfTheTries (change 1): the payment webhook records where the tries of a failed
// payment end, for the billing pass's email: the last try of a renewal failed (the end recorded, once), an upgrade's
// charge failed with a retry left (its amount kept), its last retry failed (the drop recorded with that amount).
//
// MUTATION CHECK: drop Notify from handleRenewalRetryFailure's give-up, and the renewal records no end; pass 0 to
// ApplyProrationFailure, and with no amount kept the upgrade's drop names none.
func TestBillingWebhookFailures_RecordTheEndOfTheTries(t *testing.T) {
	db := webhookTestDB(t)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	t.Run("the last try of a renewal", func(t *testing.T) {
		orgID := webhookOrgID(t)
		seedKeepDayTeam(t, db, orgID, keepDayFailedAt)
		paymentID := "tr_try_last_" + orgID
		seedRenewalTries(t, db, orgID, billing.RenewalRetryLimit, nil, paymentID)
		billing.SetMollieClientForTest(&mockMollie{getSubscription: endedSubscription,
			getPayment: renewalTryPayment(orgID, paymentID, "failed", billing.RenewalRetryLimit, billing.ChargeDateFromTime(keepDayRenewalAt), "mdt_saved", keepDayPaidAt)})
		if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
			t.Fatalf("code = %d (%s)", w.Code, w.Body.String())
		}
		ob := mustBillingRow(t, db, orgID)
		if ob.RenewalRetriesEndedAt == nil || ob.RenewalRetryAt != nil || ob.SubscriptionStatus != billingstate.StatusPastDue {
			t.Errorf("ended %v, next %v, status %s; want the end recorded, no try due, still past due", ob.RenewalRetriesEndedAt,
				ob.RenewalRetryAt, ob.SubscriptionStatus)
		}
	})
	t.Run("an upgrade's charge, then its last retry", func(t *testing.T) {
		orgID := webhookOrgID(t)
		seedWebhookBilling(t, db, orgID, "starter", billingstate.StatusActive, 10000, billing.ChargeDateFromTime(time.Now().Add(20*24*time.Hour)))
		setUpgradePending(t, db, orgID, 0, "tr_up_first_"+orgID)
		fail := func(paymentID string, cents string) {
			t.Helper()
			billing.SetMollieClientForTest(&mockMollie{getPayment: upgradeChargeFailed(orgID, paymentID, cents)})
			if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
				t.Fatalf("%s: code = %d (%s)", paymentID, w.Code, w.Body.String())
			}
		}
		fail("tr_up_first_"+orgID, "17.30")
		ob := mustBillingRow(t, db, orgID)
		if ob.UpgradeRetriesEndedAt != nil || ob.PendingPlanID == "" {
			t.Fatalf("ended %v, pending %q after the first failure; want the retries running", ob.UpgradeRetriesEndedAt, ob.PendingPlanID)
		}
		var kept *int64
		if err := db.GetDB().QueryRowContext(context.Background(),
			`SELECT upgrade_failed_amount_cents FROM organization_billing WHERE organization_id = $1`, orgID).Scan(&kept); err != nil {
			t.Fatal(err)
		}
		if kept == nil || *kept != 1730 {
			t.Errorf("kept amount %v, want 1730", kept)
		}
		setUpgradePending(t, db, orgID, billing.UpgradeRetryLimit, "tr_up_last_"+orgID)
		fail("tr_up_last_"+orgID, "15.10")
		ob = mustBillingRow(t, db, orgID)
		if ob.UpgradeRetriesEndedAt == nil || ob.UpgradeRetriesEndedAmountCents == nil || *ob.UpgradeRetriesEndedAmountCents != 1510 || ob.PendingPlanID != "" {
			t.Errorf("ended %v, amount %v, pending %q; want the drop recorded with 1510 and the upgrade gone", ob.UpgradeRetriesEndedAt,
				ob.UpgradeRetriesEndedAmountCents, ob.PendingPlanID)
		}
	})
}

// setUpgradePending stores a pending upgrade waiting on paymentID with retries made.
func setUpgradePending(t *testing.T, db *database.Client, orgID string, retries int, paymentID string) {
	t.Helper()
	if _, err := db.GetDB().ExecContext(context.Background(), `
		UPDATE organization_billing
		   SET pending_plan_id = 'business', pending_limit = 100000, pending_interval = 'month', upgrade_retries = $2,
		       upgrade_payment_id = $3, upgrade_retry_at = NULL, billing_mandate_id = 'mdt_saved'
		 WHERE organization_id = $1`, orgID, retries, paymentID); err != nil {
		t.Fatalf("set the pending upgrade: %v", err)
	}
}

// upgradeChargeFailed is an upgrade's prorated charge, failed, as Mollie returns it.
func upgradeChargeFailed(orgID, paymentID, value string) func(context.Context, string) (*mollie.Payment, error) {
	return func(ctx context.Context, id string) (*mollie.Payment, error) {
		// The pending change it was for (upgradeChargeIsFor): setUpgradePending's.
		md := map[string]interface{}{"org_id": orgID, "type": billing.PaymentTypeProrationUpgrade, "plan_id": "business",
			"interval": "month", "limit": "100000"}
		p := &mollie.Payment{ID: paymentID, Status: "failed", Amount: &mollie.Amount{Currency: "EUR", Value: value}, Metadata: md}
		p.CustomerID, p.MandateID, p.SequenceType = "cst_wh", "mdt_saved", mollie.RecurringSequence
		at := time.Now().Add(-time.Minute)
		p.FailedAt = &at
		return p, nil
	}
}

// TestBillingWebhookRenewal_TheKeptDayNeverRestartsALeavingTeam: a team that chose to cancel at the period's end had its
// subscription cancelled at Mollie at once and stays past due; a retry of Mollie's created before the cancel and paid
// later reaches the renewal webhook, and the subscription states no next charge. Nothing is started at Mollie for it (a
// replacement would charge a team on the free plan a period later, and nothing would ever cancel it): the charge is
// booked as before, dated from the payment, with no anchor.
//
// MUTATION CHECK: drop the cancelling guard from renewalPaidLate and keepRenewalDay, and a subscription is started.
func TestBillingWebhookRenewal_TheKeptDayNeverRestartsALeavingTeam(t *testing.T) {
	db := webhookTestDB(t)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	orgID := webhookOrgID(t)
	seedKeepDayTeam(t, db, orgID, keepDayFailedAt)
	if _, err := db.GetDB().ExecContext(context.Background(),
		`UPDATE organization_billing SET cancel_at_period_end = TRUE, cancel_effective_at = $2 WHERE organization_id = $1`,
		orgID, lateRetryPaidAt.Add(20*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	paymentID := "tr_mollie_retry_" + orgID
	var cancelled []string
	mock := &mockMollie{
		getSubscription: func(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
			return billing.MollieSchedule{SubscriptionID: subscriptionID, Status: "canceled", AmountCents: 2420, Currency: "EUR"}, nil
		},
		cancelSubscription: func(_ context.Context, _, subscriptionID string) error {
			cancelled = append(cancelled, subscriptionID)
			return nil
		},
		createSubscriptionWithStartDate: startsSubscription,
		listCustomerPayments:            failedRenewalListed("directdebit"),
		getPayment:                      subscriptionPayment(orgID, paymentID, "sub_wh", lateRetryPaidAt.Add(-2*time.Minute), lateRetryPaidAt),
	}
	billing.SetMollieClientForTest(mock)
	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("code = %d (%s)", w.Code, w.Body.String())
	}
	if mock.subCreateCount != 0 || len(cancelled) != 0 {
		t.Fatalf("%d subscriptions started, cancelled %v; want nothing done at Mollie for a team that is leaving", mock.subCreateCount, cancelled)
	}
	ob := mustBillingRow(t, db, orgID)
	if ob.LastPaymentID != paymentID || ob.UsageAnchorAt != nil || ob.BillingSubscriptionID != "sub_wh" {
		t.Errorf("last payment %q, anchor %v, subscription %q; want the charge booked as before: no anchor, sub_wh kept",
			ob.LastPaymentID, ob.UsageAnchorAt, ob.BillingSubscriptionID)
	}
	if got := invoicePeriodStart(t, db, paymentID); !got.Equal(lateRetryPaidAt) {
		t.Errorf("the paid period starts %v, want the payment %v", got, lateRetryPaidAt)
	}
}

// TestBillingWebhookRenewal_TheKeptDayKeepsTheTeamsNewerMethod: the team saved a new card while Mollie's retry of its
// failed renewal was pending (the card change pointed the subscription at mdt_new), and the retry, made on the old
// mandate mdt_saved, is then paid late. The replacement that keeps the billing day is pinned to mdt_new while Mollie
// states it valid: a paid retry never takes back a newer method (openAmountMandateFor's rule). When Mollie states the
// newer one invalid, or no longer has it, the replacement is pinned to mdt_saved, the mandate that just paid, so it is
// never refused.
//
// MUTATION CHECK: pin the replacement to payment.MandateID again, and the valid case is pinned to mdt_saved; pin the
// stored mandate without reading it, and the invalid and gone cases are pinned to mdt_new.
func TestBillingWebhookRenewal_TheKeptDayKeepsTheTeamsNewerMethod(t *testing.T) {
	for _, tc := range []struct {
		name   string
		newer  *billing.MollieMandate // Mollie's answer for mdt_new; nil: 410 Gone
		pinned string
	}{
		{"the newer method is valid", &billing.MollieMandate{ID: "mdt_new", Method: "creditcard", Status: "valid"}, "mdt_new"},
		{"the newer method is invalid", &billing.MollieMandate{ID: "mdt_new", Method: "creditcard", Status: "invalid"}, "mdt_saved"},
		{"the newer method is gone", nil, "mdt_saved"},
	} {
		t.Run(tc.name, func(t *testing.T) { keptDayPinned(t, tc.newer, tc.pinned) })
	}
}

func keptDayPinned(t *testing.T, newer *billing.MollieMandate, pinned string) {
	db := webhookTestDB(t)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
	orgID := webhookOrgID(t)
	seedKeepDayTeam(t, db, orgID, keepDayFailedAt)
	if _, err := db.GetDB().ExecContext(context.Background(),
		`UPDATE organization_billing SET billing_mandate_id = 'mdt_new' WHERE organization_id = $1`, orgID); err != nil {
		t.Fatal(err)
	}
	paymentID := "tr_mollie_retry_" + orgID
	mock := &mockMollie{
		getSubscription: func(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
			return billing.MollieSchedule{SubscriptionID: subscriptionID, Status: "active", NextChargeOn: billing.NewChargeDate(2027, time.January, 11),
				AmountCents: 2420, Currency: "EUR"}, nil
		},
		createSubscriptionWithStartDate: startsSubscription,
		listCustomerPayments:            failedRenewalListed("directdebit"),
		getPayment:                      subscriptionPayment(orgID, paymentID, "sub_wh", lateRetryPaidAt.Add(-2*time.Minute), lateRetryPaidAt),
		getMandate: func(_ context.Context, _, mandateID string) (billing.MollieMandate, error) {
			if mandateID == "mdt_new" && newer != nil {
				return *newer, nil
			}
			return billing.MollieMandate{}, &mollie.BaseError{Status: 410, Title: "Gone", Detail: "The mandate is no longer available"}
		},
	}
	billing.SetMollieClientForTest(mock)
	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("code = %d (%s)", w.Code, w.Body.String())
	}
	if want := "cst_wh/sub_new/" + pinned; mock.subCreateCount != 1 || len(mock.mandateSets) != 1 || mock.mandateSets[0] != want {
		t.Errorf("%d subscriptions, pinned %v; want one, pinned to %s", mock.subCreateCount, mock.mandateSets, pinned)
	}
}
