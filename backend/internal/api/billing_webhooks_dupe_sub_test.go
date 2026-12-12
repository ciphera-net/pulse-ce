//go:build !community

package api

// Second-first-payment guard (§3.1 of the 28-08 Warden support assessment).
//
// Migration 159 closed the duplicate-checkout window at the DOOR: between "clicked pay" and
// the first-payment webhook, organization_billing still reads never-subscribed, so a second
// checkout used to pass and "N completed checkouts minted N Mollie subscriptions, the
// activation upsert kept only the last id, and the earlier ones charged forever with no local
// record".
//
// Nothing closed the same window at the DESTINATION. handleFirstPayment's two existing guards
// both key on THIS payment id — the claim (redelivery) and the orphan-cancel (a prior failed
// attempt at the same id) — so any route that reaches a first payment without passing the
// pending marker still minted a second live subscription and silently orphaned the first.
//
// Test names carry "Billing" ON PURPOSE — .woodpecker/test.yml selects ./internal/api
// DB-backed tests with -run 'Billing'.

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/VictorAvelar/mollie-api-go/v4/mollie"
	"github.com/ciphera/pulse-backend/internal/billing"
	billingstate "github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/database"
)

// paidFirstPaymentAt is paidFirstPayment with an explicit capture instant, because this guard
// adjudicates ORDER and the shared fixture leaves PaidAt nil (which falls back to now()).
func paidFirstPaymentAt(orgID, paymentID string, paidAt time.Time) *mollie.Payment {
	p := paidFirstPayment(orgID, paymentID)
	t := paidAt
	p.PaidAt = &t
	return p
}

// markSubscribed puts the org in the state the guard cares about: a live subscription id, an
// active status, and a recorded last payment instant.
func markSubscribed(t *testing.T, db *database.Client, orgID, subID string, lastPaymentAt time.Time) {
	t.Helper()
	if _, err := db.GetDB().ExecContext(context.Background(), `
		UPDATE organization_billing
		   SET billing_subscription_id = $2, subscription_status = $3, last_payment_at = $4
		 WHERE organization_id = $1`,
		orgID, subID, billingstate.StatusActive, lastPaymentAt); err != nil {
		t.Fatalf("mark subscribed: %v", err)
	}
}

// TestBillingWebhookSecondFirstPayment_CancelsTheIncumbent is the duplicate-checkout case that
// got past the door.
//
// The org already has a LIVE subscription and a newer first payment lands. Before this guard the
// handler minted a second Mollie subscription and the activation upsert overwrote the id, leaving
// the first one charging forever with nothing pointing at it. It must instead converge on exactly
// one live subscription.
func TestBillingWebhookSecondFirstPayment_CancelsTheIncumbent(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "solo", billingstate.StatusActive, 100000, billing.ChargeDate{})

	// The incumbent was paid for an hour ago; the duplicate lands now.
	incumbentPaidAt := time.Now().UTC().Add(-time.Hour)
	markSubscribed(t, db, orgID, "sub_incumbent", incumbentPaidAt)

	paymentID := "tr_dupe_" + orgID
	var canceled []string
	mock := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			return paidFirstPaymentAt(orgID, paymentID, time.Now().UTC()), nil
		},
		cancelSubscription: func(ctx context.Context, customerID, subscriptionID string) error {
			canceled = append(canceled, subscriptionID)
			return nil
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}

	// 🔴 The invariant: exactly one live subscription, not two.
	if len(canceled) != 1 || canceled[0] != "sub_incumbent" {
		t.Errorf("canceled = %v, want exactly [sub_incumbent] — the superseded subscription "+
			"keeps charging otherwise, with no local record of it", canceled)
	}
	if mock.subCreateCount != 1 {
		t.Errorf("subscription created %d times, want 1", mock.subCreateCount)
	}

	ob, err := db.GetOrganizationBilling(ctx, orgID)
	if err != nil || ob == nil {
		t.Fatalf("get billing: %v", err)
	}
	if ob.BillingSubscriptionID != "sub_mock" {
		t.Errorf("subscription id = %q, want the replacement sub_mock", ob.BillingSubscriptionID)
	}
	if ob.SubscriptionStatus != billingstate.StatusActive {
		t.Errorf("status = %q, want active — the customer paid and must keep their plan",
			ob.SubscriptionStatus)
	}
}

// TestBillingWebhookSecondFirstPayment_StaleReplayChangesNothing is the case that makes the
// guard safe to have.
//
// A first-payment webhook can arrive long after the fact, so "there is already a subscription"
// does not by itself say which payment is current. A replay of a payment OLDER than the one on
// the row must not cancel a good subscription, must not mint a replacement, and must not
// overwrite next_charge_on with a stale schedule.
//
// Without this branch the guard above would be a data-loss path of its own: every late redelivery
// of a superseded checkout would cancel the customer's live subscription.
func TestBillingWebhookSecondFirstPayment_StaleReplayChangesNothing(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "solo", billingstate.StatusActive, 100000, billing.ChargeDate{})

	// The row's subscription came from a payment an hour ago; the replay is a day old.
	markSubscribed(t, db, orgID, "sub_current", time.Now().UTC().Add(-time.Hour))
	stalePaidAt := time.Now().UTC().Add(-24 * time.Hour)

	paymentID := "tr_stale_" + orgID
	var canceled []string
	mock := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			return paidFirstPaymentAt(orgID, paymentID, stalePaidAt), nil
		},
		cancelSubscription: func(ctx context.Context, customerID, subscriptionID string) error {
			canceled = append(canceled, subscriptionID)
			return nil
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	// 200, not 5xx: there is nothing to retry, and a 5xx would have Mollie redeliver forever.
	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}

	if len(canceled) != 0 {
		t.Errorf("canceled = %v, want none — a stale replay must not cancel the live subscription", canceled)
	}
	if mock.subCreateCount != 0 {
		t.Errorf("subscription created %d times, want 0", mock.subCreateCount)
	}

	ob, err := db.GetOrganizationBilling(ctx, orgID)
	if err != nil || ob == nil {
		t.Fatalf("get billing: %v", err)
	}
	if ob.BillingSubscriptionID != "sub_current" {
		t.Errorf("subscription id = %q, want sub_current untouched", ob.BillingSubscriptionID)
	}
}

// TestBillingWebhookSecondFirstPayment_StaleSubscriptionIdIsNotTreatedAsLive guards the
// condition itself.
//
// A cancelled or past-due org can retain a `billing_subscription_id`. If the guard keyed on the
// id alone it would read a legitimate RE-subscription as a duplicate and cancel a subscription
// that is not live — so the condition is the same pair the checkout guard uses, id AND
// IsSubscribed(status).
func TestBillingWebhookSecondFirstPayment_StaleSubscriptionIdIsNotTreatedAsLive(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	// Seeded with a subscription id (the shared fixture always writes sub_wh) but a CANCELED
	// status — a customer who left and is coming back.
	seedWebhookBilling(t, db, orgID, "free", billingstate.StatusCanceled, 5000, billing.ChargeDate{})

	paymentID := "tr_resub_" + orgID
	var canceled []string
	mock := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			return paidFirstPaymentAt(orgID, paymentID, time.Now().UTC()), nil
		},
		cancelSubscription: func(ctx context.Context, customerID, subscriptionID string) error {
			canceled = append(canceled, subscriptionID)
			return nil
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}
	if len(canceled) != 0 {
		t.Errorf("canceled = %v, want none — a cancelled org's stale id is not a live subscription", canceled)
	}
	if mock.subCreateCount != 1 {
		t.Errorf("subscription created %d times, want 1 — re-subscription must still work", mock.subCreateCount)
	}
}

// ── the refund mirror ────────────────────────────────────────────────────
//
// 🔴 THE DEFECT. The mirror was keyed `refund_in_<paymentID>` — once per
// PAYMENT. A payment can be refunded many times, so the second partial refund
// matched the first one's row and was dropped: no row, no metric, no alert,
// HTTP 200 back to Mollie. And because `payment.amountRefunded` is CUMULATIVE,
// the one credit note that did get written recorded the first refund's amount
// forever while Mollie's total kept growing.
//
// Everything now keys on Mollie's refund id, which is the only per-refund
// identity there is.

func twoRefunds(paymentID string) func(context.Context, string) ([]billing.MollieRefund, error) {
	return func(context.Context, string) ([]billing.MollieRefund, error) {
		return []billing.MollieRefund{
			{ID: "re_first", PaymentID: paymentID, Status: "refunded", AmountCents: 500, CreatedAt: time.Now().Add(-time.Hour)},
			{ID: "re_second", PaymentID: paymentID, Status: "refunded", AmountCents: 300, CreatedAt: time.Now()},
		}, nil
	}
}

// TestBillingRefundMirror_SecondRefundOnAPaymentIsBooked is the whole point.
func TestBillingRefundMirror_SecondRefundOnAPaymentIsBooked(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "solo", billingstate.StatusActive, 100000, billing.ChargeDate{})
	paymentID := "tr_tworefunds_" + orgID
	seedInvoiceMirror(t, db, orgID, paymentID, "BE", "domestic")

	mock := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			return paidRefundedPayment(orgID, paymentID), nil
		},
		listPaymentRefunds: twoRefunds(paymentID),
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}

	for _, rid := range []string{"re_first", "re_second"} {
		cn, err := db.GetInvoiceMirrorByPaymentID(ctx, "refund_in_"+rid)
		if err != nil || cn == nil {
			t.Fatalf("refund %s was not booked (%v). Under the old per-payment key the SECOND "+
				"refund was silently dropped — 200 to Mollie, no row, no alert.", rid, err)
		}
		if cn.DocumentType != "credit_note" {
			t.Errorf("%s document_type = %q, want credit_note", rid, cn.DocumentType)
		}
	}

	// 🔑 EACH credit note carries ITS OWN amount, never the payment's cumulative
	// total. Booking the cumulative figure per refund would over-credit by the
	// sum of every earlier refund — here it would book 1815 twice against 800 of
	// actual refunds.
	first, _ := db.GetInvoiceMirrorByPaymentID(ctx, "refund_in_re_first")
	second, _ := db.GetInvoiceMirrorByPaymentID(ctx, "refund_in_re_second")
	if first.TotalCents != -500 {
		t.Errorf("first credit note total = %d, want -500 (its own amount)", first.TotalCents)
	}
	if second.TotalCents != -300 {
		t.Errorf("second credit note total = %d, want -300 (its own amount, not the cumulative 1815)", second.TotalCents)
	}

	// And the sum is comparable to Mollie's cumulative amountRefunded, which is
	// what makes drift detectable at all.
	sum, err := db.SumCreditNotesForPayment(ctx, paymentID)
	if err != nil {
		t.Fatalf("sum credit notes: %v", err)
	}
	if sum != 800 {
		t.Errorf("credited back = %d cents, want 800 — this is the figure the reconciler "+
			"compares against Mollie's amountRefunded", sum)
	}
}

// A redelivery must not double-book. The claim is per REFUND now, so this also
// proves the per-refund claim actually works.
func TestBillingRefundMirror_RedeliveryDoesNotDoubleBook(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "solo", billingstate.StatusActive, 100000, billing.ChargeDate{})
	paymentID := "tr_redeliver_" + orgID
	seedInvoiceMirror(t, db, orgID, paymentID, "BE", "domestic")

	mock := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			return paidRefundedPayment(orgID, paymentID), nil
		},
		listPaymentRefunds: twoRefunds(paymentID),
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	router := newWebhookRouter(db)
	for i := 0; i < 3; i++ {
		if w := postWebhook(router, paymentID); w.Code != http.StatusOK {
			t.Fatalf("delivery %d: code = %d", i+1, w.Code)
		}
	}

	var n int
	if err := db.GetDB().QueryRowContext(ctx,
		`SELECT count(*) FROM invoices WHERE document_type='credit_note' AND source_payment_id=$1`,
		paymentID).Scan(&n); err != nil {
		t.Fatalf("count credit notes: %v", err)
	}
	if n != 2 {
		t.Errorf("after 3 deliveries there are %d credit notes, want exactly 2", n)
	}
	if sum, _ := db.SumCreditNotesForPayment(ctx, paymentID); sum != 800 {
		t.Errorf("credited back = %d, want 800 after redelivery (no double-count of money)", sum)
	}
}

// 🔴 THE ADJACENT HOLE. The old guard matched a downgrade's own
// `refund_<pid>_<ts>` key by LIKE prefix, so after ANY proration refund the
// FIRST manual refund on that payment was dropped as "already booked" — and the
// pattern was mis-built too: `_` is a LIKE wildcard and was never escaped.
//
// A downgrade credit note now carries the refund id like everything else, so a
// LATER, different refund on the same payment is recognised as unbooked.
func TestBillingRefundMirror_ADowngradeRefundDoesNotPoisonThePayment(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "solo", billingstate.StatusActive, 100000, billing.ChargeDate{})
	paymentID := "tr_poison_" + orgID
	seedInvoiceMirror(t, db, orgID, paymentID, "BE", "domestic")

	// A downgrade proration refund, already booked under the shared convention.
	if err := db.UpsertInvoiceMirrorInput(ctx, orgID, database.InvoiceMirrorInput{
		ProviderPaymentID: "refund_in_re_downgrade",
		AmountCents:       -100, VATCents: -21, TotalCents: -121,
		Currency: "EUR", Status: "refunded", DocumentType: "credit_note",
		BillingCountry: "BE", VATScenario: "domestic", OdooSyncStatus: "pending",
		SourcePaymentID: paymentID,
	}); err != nil {
		t.Fatalf("seed downgrade credit note: %v", err)
	}

	mock := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			return paidRefundedPayment(orgID, paymentID), nil
		},
		listPaymentRefunds: func(context.Context, string) ([]billing.MollieRefund, error) {
			return []billing.MollieRefund{
				{ID: "re_downgrade", PaymentID: paymentID, Status: "refunded", AmountCents: 121},
				{ID: "re_manual", PaymentID: paymentID, Status: "refunded", AmountCents: 400},
			}, nil
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200", w.Code)
	}

	if cn, err := db.GetInvoiceMirrorByPaymentID(ctx, "refund_in_re_manual"); err != nil || cn == nil {
		t.Fatalf("the manual refund was dropped because a downgrade refund existed on the same "+
			"payment — the exact adjacent hole this change closes (%v)", err)
	}
	// The downgrade note must not be re-booked or duplicated.
	if sum, _ := db.SumCreditNotesForPayment(ctx, paymentID); sum != 521 {
		t.Errorf("credited back = %d, want 521 (121 downgrade + 400 manual)", sum)
	}
}

// A FAILED refund moved no money and must never become a credit note.
func TestBillingRefundMirror_AFailedRefundIsNotBooked(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "solo", billingstate.StatusActive, 100000, billing.ChargeDate{})
	paymentID := "tr_failedrefund_" + orgID
	seedInvoiceMirror(t, db, orgID, paymentID, "BE", "domestic")

	mock := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			return paidRefundedPayment(orgID, paymentID), nil
		},
		listPaymentRefunds: func(context.Context, string) ([]billing.MollieRefund, error) {
			return []billing.MollieRefund{
				{ID: "re_failed", PaymentID: paymentID, Status: "failed", AmountCents: 500},
			}, nil
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200", w.Code)
	}
	if cn, _ := db.GetInvoiceMirrorByPaymentID(ctx, "refund_in_re_failed"); cn != nil {
		t.Error("a FAILED refund was booked as a credit note; no money moved")
	}
}

// 🔴 Mollie being unreachable must NOT ack the webhook. Falling through to
// ordinary paid handling would return 200 for a refund that was never booked —
// and the old code proves nothing else in the estate would ever notice.
func TestBillingRefundMirror_UnreachableMollieDoesNotAck(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "solo", billingstate.StatusActive, 100000, billing.ChargeDate{})
	paymentID := "tr_refundlisterr_" + orgID
	seedInvoiceMirror(t, db, orgID, paymentID, "BE", "domestic")

	mock := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			return paidRefundedPayment(orgID, paymentID), nil
		},
		listPaymentRefunds: func(context.Context, string) ([]billing.MollieRefund, error) {
			return nil, errors.New("mollie unreachable")
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusInternalServerError {
		t.Fatalf("code = %d, want 500 so Mollie redelivers — a 200 here acks a refund that was "+
			"never booked", w.Code)
	}
}
