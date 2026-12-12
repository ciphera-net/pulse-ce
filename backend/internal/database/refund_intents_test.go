//go:build !community

package database

import (
	"context"
	"testing"
)

// DB-backed tests for the in-flight refund record (migration 173).
//
// 🔴 WHY REAL SQL. The whole defect was arithmetic over a table: `refundable`
// was charge − SUM(credit notes), and a credit note only exists after Mollie
// settles. A mocked store returns whatever it was told to and would have agreed
// with the broken version. The partial indexes, the NULL semantics of
// settled_at/failed_at, and the ON CONFLICT are all Postgres behaviour.
//
// Gated on TEST_DATABASE_URL like the other billing DB tests, and registered in
// .woodpecker/test.yml's -run allowlist — an unregistered DB test skips locally
// AND is filtered out of CI, so it reports green having never run.

const (
	riOrg     = "11111111-1111-4111-8111-111111111111"
	riPayment = "tr_intent_test_payment"
)

func riCleanup(t *testing.T, c *Client) {
	t.Helper()
	_, _ = c.getDB().ExecContext(context.Background(),
		`DELETE FROM refund_intents WHERE source_payment_id = $1`, riPayment)
}

func riIntent(refundID string, cents int64) RefundIntent {
	return RefundIntent{
		RefundID:        refundID,
		OrgID:           riOrg,
		SourcePaymentID: riPayment,
		AmountCents:     cents,
		Currency:        "EUR",
		Reason:          "Goodwill",
	}
}

// 🔴 THE DEFECT, PINNED. An issued refund must reduce what remains IMMEDIATELY,
// not when Mollie gets round to settling it. Measured on production 01-09-2026:
// Warden offered refundable=847 ninety seconds after 847 had been refunded.
func TestRefundIntentIsSubtractedWhileInFlightAndReleasedOnSettle(t *testing.T) {
	c := billingTxTestDB(t)
	riCleanup(t, c)
	t.Cleanup(func() { riCleanup(t, c) })
	ctx := context.Background()

	if err := c.InsertRefundIntent(ctx, riIntent("re_intent_1", 847), nil); err != nil {
		t.Fatalf("insert: %v", err)
	}
	got, err := c.SumInFlightRefundsForPayment(ctx, riPayment)
	if err != nil {
		t.Fatalf("sum: %v", err)
	}
	if got != 847 {
		t.Fatalf("in-flight total = %d, want 847 — an issued refund that is not subtracted is a "+
			"Refund button on a payment with nothing left", got)
	}

	// Once the credit note exists, the intent has done its job. Leaving it in
	// flight would subtract the same money twice — once here, once as the credit
	// note — and the payment would look un-refundable forever.
	// 🔑 The bool is the ORIGIN signal: a match means pulse issued this refund.
	wasOurs, err := c.SettleRefundIntent(ctx, "re_intent_1")
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if !wasOurs {
		t.Fatal("settling an intent pulse wrote reported NOT ours — the refund would be alerted " +
			"as an unreconciled dashboard refund, which is the wording this label exists to fix")
	}
	got, err = c.SumInFlightRefundsForPayment(ctx, riPayment)
	if err != nil {
		t.Fatalf("sum after settle: %v", err)
	}
	if got != 0 {
		t.Fatalf("in-flight total after settle = %d, want 0 — the credit note now carries it", got)
	}
}

// 🔴 A FAILED REFUND MOVED NO MONEY. Left in flight it would make the payment
// permanently un-refundable — the mirror image of the defect this table fixes.
func TestRefundIntentFailedStopsBeingSubtracted(t *testing.T) {
	c := billingTxTestDB(t)
	riCleanup(t, c)
	t.Cleanup(func() { riCleanup(t, c) })
	ctx := context.Background()

	if err := c.InsertRefundIntent(ctx, riIntent("re_intent_fail", 500), nil); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := c.FailRefundIntent(ctx, "re_intent_fail"); err != nil {
		t.Fatalf("fail: %v", err)
	}
	got, err := c.SumInFlightRefundsForPayment(ctx, riPayment)
	if err != nil {
		t.Fatalf("sum: %v", err)
	}
	if got != 0 {
		t.Fatalf("a FAILED refund still counts as in flight (%d) — the payment can never be refunded again", got)
	}
}

// Keyed on Mollie's refund id, so a retried caller cannot double-count. This is
// the same lesson that produced `refund_in_<refundID>` after the payment-keyed
// mirror silently dropped every refund after the first.
func TestRefundIntentIsIdempotentOnTheMollieRefundID(t *testing.T) {
	c := billingTxTestDB(t)
	riCleanup(t, c)
	t.Cleanup(func() { riCleanup(t, c) })
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		if err := c.InsertRefundIntent(ctx, riIntent("re_intent_dup", 847), nil); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	got, err := c.SumInFlightRefundsForPayment(ctx, riPayment)
	if err != nil {
		t.Fatalf("sum: %v", err)
	}
	if got != 847 {
		t.Fatalf("three inserts of one refund total %d, want 847 — a retry double-counted and the "+
			"payment now looks over-refunded", got)
	}
}

// ⚠️ A refund made in the MOLLIE DASHBOARD has no intent row here. Its webhook
// must still book the credit note, so settling an unknown id is a no-op and NOT
// an error: "no intent" means "pulse did not issue this", never "failure".
func TestRefundIntentSettlingADashboardRefundIsANoOp(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	wasOurs, err := c.SettleRefundIntent(ctx, "re_never_issued_by_pulse")
	if err != nil {
		t.Fatalf("settling an unknown refund must not error (a dashboard refund has no intent): %v", err)
	}
	// 🔴 AND IT MUST REPORT "not ours". That false is what routes a dashboard
	// refund to PulseBillingRefundUnreconciled instead of the quiet confirmation.
	if wasOurs {
		t.Fatal("a refund pulse never issued was reported as ours — a dashboard refund would then " +
			"be announced as a routine settlement and nobody would reconcile it")
	}
	if err := c.FailRefundIntent(ctx, "re_never_issued_by_pulse"); err != nil {
		t.Fatalf("failing an unknown refund must not error: %v", err)
	}
}

// Two partial refunds against one payment each count, because each is its own
// economic event with its own Mollie id.
func TestRefundIntentPartialsAccumulatePerRefund(t *testing.T) {
	c := billingTxTestDB(t)
	riCleanup(t, c)
	t.Cleanup(func() { riCleanup(t, c) })
	ctx := context.Background()

	if err := c.InsertRefundIntent(ctx, riIntent("re_part_a", 400), nil); err != nil {
		t.Fatalf("insert a: %v", err)
	}
	if err := c.InsertRefundIntent(ctx, riIntent("re_part_b", 447), nil); err != nil {
		t.Fatalf("insert b: %v", err)
	}
	got, err := c.SumInFlightRefundsForPayment(ctx, riPayment)
	if err != nil {
		t.Fatalf("sum: %v", err)
	}
	if got != 847 {
		t.Fatalf("two partial refunds total %d, want 847", got)
	}

	// The list an operator sees: only what is still in flight.
	list, err := c.ListInFlightRefunds(ctx, riOrg)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("ListInFlightRefunds returned %d rows, want 2", len(list))
	}
	if _, err := c.SettleRefundIntent(ctx, "re_part_a"); err != nil {
		t.Fatalf("settle a: %v", err)
	}
	list, err = c.ListInFlightRefunds(ctx, riOrg)
	if err != nil {
		t.Fatalf("list after settle: %v", err)
	}
	if len(list) != 1 || list[0].RefundID != "re_part_b" {
		t.Fatalf("a settled refund is still listed as in flight: %+v", list)
	}
}
