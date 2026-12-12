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

// paidRenewalPayment builds a paid recurring payment on an existing subscription —
// the shape a Mollie renewal webhook resolves to. paidAt is the authority's own
// capture instant, which the handler must use in preference to time.Now().
func paidRenewalPayment(orgID, paymentID, subscriptionID string, paidAt time.Time) *mollie.Payment {
	p := &mollie.Payment{
		ID:       paymentID,
		Status:   "paid",
		Amount:   &mollie.Amount{Currency: "EUR", Value: "8.47"},
		PaidAt:   &paidAt,
		Metadata: map[string]interface{}{"org_id": orgID},
	}
	p.CustomerID = "cst_wh"
	p.SubscriptionID = subscriptionID
	return p
}

func mustBilling(t *testing.T, db *database.Client, orgID string) *database.OrganizationBilling {
	t.Helper()
	ob, err := db.GetOrganizationBilling(context.Background(), orgID)
	if err != nil || ob == nil {
		t.Fatalf("get billing for %s: %v (row %v)", orgID, err, ob)
	}
	return ob
}

// TestBillingWebhookRenewal_StoresMolliesDateNotOurArithmetic is the semantic
// detector for decision D2.
//
// The fake deliberately returns a nextPaymentDate that our own arithmetic would
// NEVER produce — 2026-09-02, where AddIntervalDate(paidAt=15-08, "month") gives
// 2026-09-15. If the handler is still computing the schedule locally, the stored
// value is 09-15 and this fails. A grep-for-addInterval guard would only pretend to
// check this: syntactic detectors have burned this codebase before (the "all 52
// selected" CI guard that was silence, and 4 tests that never ran).
func TestBillingWebhookRenewal_StoresMolliesDateNotOurArithmetic(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "solo", billingstate.StatusActive, 10000,
		billing.NewChargeDate(2026, time.August, 15))
	paymentID := "tr_auth_" + orgID

	paidAt := time.Date(2026, 8, 15, 2, 50, 24, 0, time.UTC)
	mollieSaysNext := billing.NewChargeDate(2026, time.September, 2)
	// Sanity: the value under test must differ from what local arithmetic yields,
	// or the assertion below cannot distinguish the two implementations.
	if ourArithmetic := billing.AddIntervalDate(billing.ChargeDateFromTime(paidAt), "month"); ourArithmetic.Equal(mollieSaysNext) {
		t.Fatalf("fixture is useless: Mollie's date %v equals our arithmetic %v", mollieSaysNext, ourArithmetic)
	}

	mock := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			return paidRenewalPayment(orgID, paymentID, "sub_wh", paidAt), nil
		},
		getSubscription: func(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
			return billing.MollieSchedule{
				SubscriptionID: subscriptionID, Status: "active", NextChargeOn: mollieSaysNext,
			}, nil
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("renewal: code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}

	ob := mustBilling(t, db, orgID)
	if !ob.NextChargeOn.Equal(mollieSaysNext) {
		t.Errorf("next_charge_on = %v, want %v (Mollie's own answer). Getting %v back would mean the schedule is still being computed locally.",
			ob.NextChargeOn, mollieSaysNext, billing.AddIntervalDate(billing.ChargeDateFromTime(paidAt), "month"))
	}

	// The invoice period must run between the two authority values, so a replay
	// books the period the money was FOR, not the period of the replay.
	m, err := db.GetInvoiceMirrorByPaymentID(context.Background(), paymentID)
	if err != nil || m == nil {
		t.Fatalf("invoice mirror: %v (mirror %v)", err, m)
	}
	if m.PeriodStart == nil || m.PeriodEnd == nil {
		t.Fatalf("service period not persisted: start=%v end=%v", m.PeriodStart, m.PeriodEnd)
	}
	if !m.PeriodStart.Equal(paidAt) {
		t.Errorf("period_start = %v, want the payment's own paidAt %v (not the replay instant)", m.PeriodStart, paidAt)
	}
	if want := mollieSaysNext.StartOfDayUTC(); !m.PeriodEnd.Equal(want) {
		t.Errorf("period_end = %v, want %v (start of Mollie's next charge day)", m.PeriodEnd, want)
	}
}

// TestBillingWebhookRenewal_EarlyChargeIsProcessed replays the 15-08-2026 incident
// exactly, with the opposite outcome required.
//
// 🔴 RED on the pre-15-08 code. There, `time.Now().Before(current_period_end)` saw
// a period that had not "ended" — because the stored instant carried the checkout's
// 23:24 time-of-day while Mollie charges on the calendar date at ~02:50 — logged
// "renewal skipped, period not ended", wrote last_payment_id WITHOUT booking
// anything, and returned 200 so Mollie never redelivered. Money captured, no
// invoice, no Odoo, no email.
//
// The schedule here is deliberately IN THE FUTURE relative to the charge, which is
// precisely the condition the old guard refused on.
func TestBillingWebhookRenewal_EarlyChargeIsProcessed(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)

	// next_charge_on a fortnight out; the charge lands today. The old guard would
	// have skipped this.
	future := billing.ChargeDateFromTime(time.Now().AddDate(0, 0, 14))
	seedWebhookBilling(t, db, orgID, "solo", billingstate.StatusActive, 10000, future)
	paymentID := "tr_early_" + orgID

	// Truncated for the same reason as the replay test below: Postgres stores
	// microseconds, Linux time.Now() produces nanoseconds, and macOS cannot
	// reproduce the difference.
	paidAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	molliesNext := billing.ChargeDateFromTime(time.Now().AddDate(0, 1, 0))

	mock := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			return paidRenewalPayment(orgID, paymentID, "sub_wh", paidAt), nil
		},
		getSubscription: func(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
			return billing.MollieSchedule{SubscriptionID: subscriptionID, Status: "active", NextChargeOn: molliesNext}, nil
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("early renewal: code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}

	// The three things the incident produced none of.
	m, err := db.GetInvoiceMirrorByPaymentID(ctx, paymentID)
	if err != nil {
		t.Fatalf("invoice mirror: %v", err)
	}
	if m == nil {
		t.Fatal("no invoice mirror — the charge was accepted and never booked, which is the incident")
	}
	ob := mustBilling(t, db, orgID)
	if ob.LastPaymentID != paymentID {
		t.Errorf("last_payment_id = %q, want %q", ob.LastPaymentID, paymentID)
	}
	if !ob.NextChargeOn.Equal(molliesNext) {
		t.Errorf("next_charge_on = %v, want %v — the schedule did not advance", ob.NextChargeOn, molliesNext)
	}
	// last_payment_at now means "latest RECONCILED payment"; it must agree with the
	// id beside it. Production showed 15-07 paired with the 15-08 payment's id.
	if ob.LastPaymentAt == nil || ob.LastPaymentAt.Sub(paidAt).Abs() > time.Minute {
		t.Errorf("last_payment_at = %v, want ~%v — the two columns must describe the same payment", ob.LastPaymentAt, paidAt)
	}
}

// TestBillingWebhookRenewal_DuplicateDeliveryAdvancesOnce: idempotency is the claim
// ledger's job, keyed on (payment_id, event_type). With the clock guard gone this is
// the ONLY thing standing between a redelivery and a double period advance, so it is
// asserted directly rather than inferred.
func TestBillingWebhookRenewal_DuplicateDeliveryAdvancesOnce(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "solo", billingstate.StatusActive, 10000,
		billing.NewChargeDate(2026, time.August, 15))
	paymentID := "tr_dup_" + orgID

	paidAt := time.Date(2026, 8, 15, 2, 50, 24, 0, time.UTC)
	first := billing.NewChargeDate(2026, time.September, 15)
	// If a second delivery were processed, the fake would hand back a LATER date and
	// the stored value would move — a visible double advance.
	second := billing.NewChargeDate(2026, time.October, 15)

	calls := 0
	mock := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			return paidRenewalPayment(orgID, paymentID, "sub_wh", paidAt), nil
		},
		getSubscription: func(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
			calls++
			next := first
			if calls > 1 {
				next = second
			}
			return billing.MollieSchedule{SubscriptionID: subscriptionID, Status: "active", NextChargeOn: next}, nil
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	router := newWebhookRouter(db)
	for i := 0; i < 3; i++ {
		if w := postWebhook(router, paymentID); w.Code != http.StatusOK {
			t.Fatalf("delivery %d: code = %d, want 200 (body %s)", i+1, w.Code, w.Body.String())
		}
	}

	ob := mustBilling(t, db, orgID)
	if !ob.NextChargeOn.Equal(first) {
		t.Errorf("next_charge_on = %v after 3 deliveries, want %v — the period advanced more than once", ob.NextChargeOn, first)
	}

	var invoices int
	if err := db.GetDB().QueryRowContext(ctx,
		`SELECT count(*) FROM invoices WHERE provider_payment_id = $1`, paymentID).Scan(&invoices); err != nil {
		t.Fatalf("count invoices: %v", err)
	}
	if invoices != 1 {
		t.Errorf("invoice count = %d, want exactly 1 per captured payment", invoices)
	}
}

// TestBillingWebhookRenewal_NoBillingRowIs500 upgrades the last silently-acking path
// on the renewal flow. Money captured for an org we cannot bill is a critical
// inconsistency; a 200 told Mollie it was durably accepted by a path that accepted
// nothing, so it was never redelivered and left no claim row to find it by.
func TestBillingWebhookRenewal_NoBillingRowIs500(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	// Deliberately NO billing row seeded. The org id travels in metadata.
	paymentID := "tr_norow_" + orgID
	t.Cleanup(func() {
		_, _ = db.GetDB().ExecContext(ctx, `DELETE FROM billing_webhook_events WHERE org_id = $1`, orgID)
	})

	mock := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			return paidRenewalPayment(orgID, paymentID, "sub_wh", time.Now().UTC()), nil
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	w := postWebhook(newWebhookRouter(db), paymentID)
	if w.Code != http.StatusInternalServerError {
		t.Errorf("code = %d, want 500 so Mollie redelivers and the failure is not silently accepted", w.Code)
	}

	// The claim row is the durable record of WHY, which a bare 200 left nowhere.
	var status, lastErr string
	err := db.GetDB().QueryRowContext(ctx,
		`SELECT status, last_error FROM billing_webhook_events WHERE payment_id = $1 AND event_type = $2`,
		paymentID, billingstate.EventRenewal).Scan(&status, &lastErr)
	if err != nil {
		t.Fatalf("no claim row recorded for a failed renewal: %v", err)
	}
	if status != billingstate.WebhookFailed {
		t.Errorf("claim status = %q, want %q", status, billingstate.WebhookFailed)
	}
	if lastErr == "" {
		t.Error("last_error is empty — the claim row must record why")
	}
}

// TestBillingWebhookRenewal_MollieUnreachableIs500: the schedule read happens before
// the claim completes, so a provider outage must fail the claim and ask for
// redelivery rather than book a period against a date we had to guess.
func TestBillingWebhookRenewal_MollieUnreachableIs500(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "solo", billingstate.StatusActive, 10000,
		billing.NewChargeDate(2026, time.August, 15))
	paymentID := "tr_unreach_" + orgID

	mock := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			return paidRenewalPayment(orgID, paymentID, "sub_wh", time.Now().UTC()), nil
		},
		getSubscription: func(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
			return billing.MollieSchedule{}, context.DeadlineExceeded
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusInternalServerError {
		t.Errorf("code = %d, want 500 so Mollie redelivers", w.Code)
	}

	// Nothing booked, and the schedule untouched.
	m, err := db.GetInvoiceMirrorByPaymentID(ctx, paymentID)
	if err != nil {
		t.Fatalf("invoice mirror lookup: %v", err)
	}
	if m != nil {
		t.Error("an invoice was booked despite the schedule read failing")
	}
	if ob := mustBilling(t, db, orgID); !ob.NextChargeOn.Equal(billing.NewChargeDate(2026, time.August, 15)) {
		t.Errorf("next_charge_on moved to %v on a failed pass", ob.NextChargeOn)
	}
}

// TestBillingWebhookFirstPayment_StoresTheEchoedSchedule: the create response's
// nextPaymentDate is what gets stored, not the start date we proposed. They differ
// here on purpose — Mollie is free to schedule differently from our proposal, and
// before 15-08-2026 the response was thrown away entirely.
func TestBillingWebhookFirstPayment_StoresTheEchoedSchedule(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "free", "", 5000, billing.ChargeDate{})
	paymentID := "tr_echo_" + orgID

	echoed := billing.NewChargeDate(2026, time.November, 3)

	mock := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			p := paidFirstPayment(orgID, paymentID)
			paidAt := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
			p.PaidAt = &paidAt
			return p, nil
		},
		createSubscriptionWithStartDate: func(ctx context.Context, customerID string, amountCents int64, interval, description, webhookURL string, startDate billing.ChargeDate) (billing.MollieSchedule, error) {
			return billing.MollieSchedule{SubscriptionID: "sub_echo", Status: "active", StartOn: startDate, NextChargeOn: echoed}, nil
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("first payment: code = %d, want 200 (body %s)", w.Code, w.Body.String())
	}

	// What we PROPOSED (paidAt + 1 month = 2026-11-01) must differ from what Mollie
	// echoed, or this proves nothing.
	if mock.proposedStart.Equal(echoed) {
		t.Fatalf("fixture is useless: proposal %v equals the echo %v", mock.proposedStart, echoed)
	}
	ob := mustBilling(t, db, orgID)
	if !ob.NextChargeOn.Equal(echoed) {
		t.Errorf("next_charge_on = %v, want the ECHO %v (we proposed %v)", ob.NextChargeOn, echoed, mock.proposedStart)
	}
}

// TestBillingWebhookRenewal_PaidAtDrivesThePeriodNotReplayTime is the property phase
// 4's replay of the dropped €8.47 renewal rests on: re-delivering a month-old
// webhook must book the period the money was for.
func TestBillingWebhookRenewal_PaidAtDrivesThePeriodNotReplayTime(t *testing.T) {
	db := webhookTestDB(t)
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "solo", billingstate.StatusActive, 10000,
		billing.NewChargeDate(2026, time.August, 15))
	paymentID := "tr_replay_" + orgID

	// A capture from well in the past, replayed now.
	//
	// 🔴 Truncated to MICROSECONDS, and this is not cosmetic. Postgres timestamptz
	// has microsecond resolution, so a paidAt carrying nanoseconds does not survive
	// the round-trip: CI failed with
	//   period_start = 2026-07-17 00:07:57.771157 +0000 UTC
	//   want         = 2026-07-17 00:07:57.771157467 +0000 UTC
	//
	// ⚠️ THIS CANNOT BE REPRODUCED ON macOS. Darwin's time.Now() is
	// microsecond-granular — measured 0/200 samples with a sub-microsecond
	// remainder — so paidAt is already truncated there and the assertion passes
	// whether or not this call is present. Linux CI gives real nanoseconds and it
	// fails every time. Any test comparing a time.Now()-derived instant against one
	// read back from Postgres must truncate, and a green local run is no evidence
	// either way. Same family as the arm64-vs-amd64 .5-rounding divergence already
	// recorded in this repo: the developer machine cannot see it.
	paidAt := time.Now().UTC().AddDate(0, 0, -30).Truncate(time.Microsecond)
	molliesNext := billing.ChargeDateFromTime(paidAt.AddDate(0, 1, 0))

	mock := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			return paidRenewalPayment(orgID, paymentID, "sub_wh", paidAt), nil
		},
		getSubscription: func(ctx context.Context, customerID, subscriptionID string) (billing.MollieSchedule, error) {
			return billing.MollieSchedule{SubscriptionID: subscriptionID, Status: "active", NextChargeOn: molliesNext}, nil
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("replay: code = %d, want 200", w.Code)
	}

	m, err := db.GetInvoiceMirrorByPaymentID(context.Background(), paymentID)
	if err != nil || m == nil || m.PeriodStart == nil {
		t.Fatalf("invoice mirror: %v (mirror %v)", err, m)
	}
	if !m.PeriodStart.Equal(paidAt) {
		t.Errorf("period_start = %v, want %v — a replay must book the period the money was FOR, not the replay instant",
			m.PeriodStart, paidAt)
	}
	if time.Since(*m.PeriodStart) < 29*24*time.Hour {
		t.Errorf("period_start %v is close to now; the handler is using replay time", m.PeriodStart)
	}
}
