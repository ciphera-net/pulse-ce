//go:build !community

package database

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	_ "github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/billingstate"
)

// Integration tests for the composite billing transactions, lifecycle-worker DB
// operations, Odoo sync job store, and OSS threshold sum. Gated on
// TEST_DATABASE_URL exactly like billing_anonymize_test.go; self-skips when unset.
//
// Spin up an ephemeral DB and run migrations, then:
//   docker run -d --name billing-test-pg -p 55432:5432 \
//     -e POSTGRES_USER=pulse -e POSTGRES_PASSWORD=pulse_test -e POSTGRES_DB=pulse_test postgres:16-alpine
//   DATABASE_URL=postgres://pulse:pulse_test@localhost:55432/pulse_test?sslmode=disable go run ./cmd/migrate
//   TEST_DATABASE_URL=postgres://pulse:pulse_test@localhost:55432/pulse_test?sslmode=disable go test ./internal/database/ -run Billing

// billingTxTestDB opens a Client against TEST_DATABASE_URL, skipping when unset.
func billingTxTestDB(t *testing.T) *Client {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping billing DB integration test")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return NewClientFromDB(db)
}

// uniqueOrgID returns a deterministic-but-unique UUID for a test so parallel or
// repeated runs don't collide. It embeds a counter tail into a fixed prefix.
var orgCounter int

func uniqueOrgID(t *testing.T) string {
	t.Helper()
	orgCounter++
	// Valid UUID v4-shaped string; the tail encodes the counter for readability.
	return fmt.Sprintf("00000000-0000-4000-8000-%012x", orgCounter)
}

// seedBilling inserts a billing row for orgID with the given plan/status/limit and
// registers cleanup of the org's billing + invoice + webhook-event rows.
func seedBilling(t *testing.T, c *Client, orgID, planID, status string, limit int64, nextChargeOn billingstate.ChargeDate) {
	t.Helper()
	ctx := context.Background()
	_, err := c.getDB().ExecContext(ctx, `
		INSERT INTO organization_billing
			(organization_id, billing_customer_id, billing_subscription_id, plan_id, billing_interval,
			 pageview_limit, subscription_status, next_charge_on, created_at, updated_at)
		VALUES ($1, 'cst_seed', 'sub_seed', $2, 'month', $3, $4, $5, NOW(), NOW())`,
		orgID, planID, limit, status, nextChargeOn)
	if err != nil {
		t.Fatalf("seed billing: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.getDB().ExecContext(ctx, `DELETE FROM organization_billing WHERE organization_id = $1`, orgID)
		_, _ = c.getDB().ExecContext(ctx, `DELETE FROM invoices WHERE org_id = $1`, orgID)
		_, _ = c.getDB().ExecContext(ctx, `DELETE FROM billing_webhook_events WHERE org_id = $1`, orgID)
	})
}

func mustGetBilling(t *testing.T, c *Client, orgID string) *OrganizationBilling {
	t.Helper()
	ob, err := c.GetOrganizationBilling(context.Background(), orgID)
	if err != nil {
		t.Fatalf("get billing: %v", err)
	}
	if ob == nil {
		t.Fatalf("billing row for %s not found", orgID)
	}
	return ob
}

func freeTier() FreeEntitlements {
	return FreeEntitlements{PlanID: "free", PageviewLimit: 5000}
}

// ---------- Claim ledger ----------

func TestBillingClaimWebhookEvent_ClaimDupReclaim(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	orgID := uniqueOrgID(t)
	paymentID := "tr_claim_" + orgID
	et := billingstate.EventFirstPayment
	t.Cleanup(func() {
		_, _ = c.getDB().ExecContext(ctx, `DELETE FROM billing_webhook_events WHERE payment_id = $1`, paymentID)
	})

	// First claim wins.
	claimed, err := c.ClaimWebhookEvent(ctx, paymentID, et, orgID)
	if err != nil {
		t.Fatalf("first claim: %v", err)
	}
	if !claimed {
		t.Fatal("first claim = false, want true")
	}

	// Second claim on a fresh 'processing' row is a duplicate → false.
	claimed2, err := c.ClaimWebhookEvent(ctx, paymentID, et, orgID)
	if err != nil {
		t.Fatalf("second claim: %v", err)
	}
	if claimed2 {
		t.Error("duplicate claim of a fresh processing row = true, want false")
	}

	// Marking done → subsequent claims stay false (idempotent handler no-op).
	if err := c.CompleteWebhookEvent(ctx, paymentID, et); err != nil {
		t.Fatalf("complete: %v", err)
	}
	claimedAfterDone, err := c.ClaimWebhookEvent(ctx, paymentID, et, orgID)
	if err != nil {
		t.Fatalf("claim after done: %v", err)
	}
	if claimedAfterDone {
		t.Error("claim of a done row = true, want false")
	}

	// A failed row may be reclaimed by a redelivery.
	if err := c.FailWebhookEvent(ctx, paymentID, et, "boom"); err != nil {
		t.Fatalf("fail: %v", err)
	}
	reclaimed, err := c.ClaimWebhookEvent(ctx, paymentID, et, orgID)
	if err != nil {
		t.Fatalf("reclaim failed row: %v", err)
	}
	if !reclaimed {
		t.Error("reclaim of a failed row = false, want true")
	}
	// attempts should have incremented across the reclaims (>=2).
	attempts, err := c.GetWebhookEventAttempts(ctx, paymentID, et)
	if err != nil {
		t.Fatalf("get attempts: %v", err)
	}
	if attempts < 2 {
		t.Errorf("attempts = %d, want >= 2 after a reclaim", attempts)
	}
}

func TestBillingClaimWebhookEvent_StaleProcessingReclaim(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	orgID := uniqueOrgID(t)
	paymentID := "tr_stale_" + orgID
	et := billingstate.EventRenewal
	t.Cleanup(func() {
		_, _ = c.getDB().ExecContext(ctx, `DELETE FROM billing_webhook_events WHERE payment_id = $1`, paymentID)
	})

	if claimed, err := c.ClaimWebhookEvent(ctx, paymentID, et, orgID); err != nil || !claimed {
		t.Fatalf("initial claim: claimed=%v err=%v", claimed, err)
	}
	// Backdate claimed_at past the reclaim window to simulate a dead handler.
	if _, err := c.getDB().ExecContext(ctx,
		`UPDATE billing_webhook_events SET claimed_at = NOW() - interval '11 minutes' WHERE payment_id = $1 AND event_type = $2`,
		paymentID, et); err != nil {
		t.Fatalf("backdate: %v", err)
	}
	reclaimed, err := c.ClaimWebhookEvent(ctx, paymentID, et, orgID)
	if err != nil {
		t.Fatalf("reclaim stale: %v", err)
	}
	if !reclaimed {
		t.Error("reclaim of a stale processing row = false, want true")
	}
}

// ---------- Checkout-pending marker (migration 159) ----------

func TestBillingCheckoutPendingMarker(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	orgID := uniqueOrgID(t)

	// No billing row at all: nothing pending, and NOT an error — that is the
	// state of every org that never started a checkout.
	if id, at, err := c.GetCheckoutPending(ctx, orgID); err != nil || id != "" || at != nil {
		t.Fatalf("no-row GetCheckoutPending = (%q, %v, %v), want empty/nil/nil", id, at, err)
	}

	// Setting the marker without a billing row must fail LOUDLY: a guard that
	// silently never arms is the exact F-A4 write-nothing-report-ok class.
	if err := c.SetCheckoutPending(ctx, orgID, "tr_x"); err == nil {
		t.Fatal("SetCheckoutPending with no billing row = nil error, want failure")
	}

	seedBilling(t, c, orgID, "free", "", 5000, billingstate.ChargeDate{})

	if err := c.SetCheckoutPending(ctx, orgID, "tr_pending_1"); err != nil {
		t.Fatalf("SetCheckoutPending: %v", err)
	}
	id, at, err := c.GetCheckoutPending(ctx, orgID)
	if err != nil {
		t.Fatalf("GetCheckoutPending: %v", err)
	}
	if id != "tr_pending_1" || at == nil {
		t.Errorf("marker = (%q, %v), want (tr_pending_1, non-nil)", id, at)
	}

	if err := c.ClearCheckoutPending(ctx, orgID); err != nil {
		t.Fatalf("ClearCheckoutPending: %v", err)
	}
	if id, at, err := c.GetCheckoutPending(ctx, orgID); err != nil || id != "" || at != nil {
		t.Errorf("after clear = (%q, %v, %v), want empty/nil/nil", id, at, err)
	}
}

// ---------- A checkout whose payment did not go through (migration 299) ----------

// TestBillingMarkCheckoutFailed: the webhook marks the failure only while the marker names that payment, the mark
// clears the marker in the same statement, and the next checkout (or any clearing of the marker) resets it. A late
// webhook for an older payment never marks a newer checkout (billing audit 06-12-2026, fault 9).
func TestBillingMarkCheckoutFailed(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	orgID := uniqueOrgID(t)
	failedAt := func() *time.Time {
		t.Helper()
		b, err := c.GetOrganizationBilling(ctx, orgID)
		if err != nil || b == nil {
			t.Fatalf("GetOrganizationBilling = (%v, %v)", b, err)
		}
		return b.CheckoutFailedAt
	}

	// No billing row: nothing to mark, and no error.
	if marked, err := c.MarkCheckoutFailed(ctx, orgID, "tr_none"); err != nil || marked {
		t.Fatalf("no-row MarkCheckoutFailed = (%v, %v), want (false, nil)", marked, err)
	}
	seedBilling(t, c, orgID, "free", "", 5000, billingstate.ChargeDate{})
	if got := failedAt(); got != nil {
		t.Fatalf("a fresh row's checkout_failed_at = %v, want nil", got)
	}

	if err := c.SetCheckoutPending(ctx, orgID, "tr_first"); err != nil {
		t.Fatalf("SetCheckoutPending: %v", err)
	}
	// Another payment's failure (a payment-method check, an older checkout) changes nothing.
	if marked, err := c.MarkCheckoutFailed(ctx, orgID, "tr_other"); err != nil || marked {
		t.Fatalf("MarkCheckoutFailed(other payment) = (%v, %v), want (false, nil)", marked, err)
	}
	if id, _, _ := c.GetCheckoutPending(ctx, orgID); id != "tr_first" || failedAt() != nil {
		t.Fatalf("after another payment's failure: marker %q, failed_at %v; want tr_first, nil", id, failedAt())
	}
	// An empty id never matches the cleared marker's ''.
	if marked, err := c.MarkCheckoutFailed(ctx, orgID, ""); err != nil || marked {
		t.Fatalf("MarkCheckoutFailed(\"\") = (%v, %v), want (false, nil)", marked, err)
	}

	// The marker's own payment: marked, and the marker cleared in the same statement.
	if marked, err := c.MarkCheckoutFailed(ctx, orgID, "tr_first"); err != nil || !marked {
		t.Fatalf("MarkCheckoutFailed(tr_first) = (%v, %v), want (true, nil)", marked, err)
	}
	if id, at, _ := c.GetCheckoutPending(ctx, orgID); id != "" || at != nil {
		t.Errorf("after the mark the marker = (%q, %v), want empty/nil", id, at)
	}
	if failedAt() == nil {
		t.Fatal("after the mark checkout_failed_at is nil, want the time of the failure")
	}
	// A second webhook for the same payment finds no marker and marks nothing more.
	if marked, err := c.MarkCheckoutFailed(ctx, orgID, "tr_first"); err != nil || marked {
		t.Fatalf("second MarkCheckoutFailed(tr_first) = (%v, %v), want (false, nil)", marked, err)
	}

	// The next checkout resets the failure.
	if err := c.SetCheckoutPending(ctx, orgID, "tr_second"); err != nil {
		t.Fatalf("SetCheckoutPending(second): %v", err)
	}
	if got := failedAt(); got != nil {
		t.Errorf("after the next checkout checkout_failed_at = %v, want nil", got)
	}
	// And any other clearing of the marker resets it too.
	if marked, err := c.MarkCheckoutFailed(ctx, orgID, "tr_second"); err != nil || !marked {
		t.Fatalf("MarkCheckoutFailed(tr_second) = (%v, %v), want (true, nil)", marked, err)
	}
	if err := c.ClearCheckoutPending(ctx, orgID); err != nil {
		t.Fatalf("ClearCheckoutPending: %v", err)
	}
	if got := failedAt(); got != nil {
		t.Errorf("after ClearCheckoutPending checkout_failed_at = %v, want nil", got)
	}
}

// ---------- Activation ----------

func TestBillingApplySubscriptionActivation(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	orgID := uniqueOrgID(t)
	seedBilling(t, c, orgID, "free", "", 5000, billingstate.ChargeDate{})
	paymentID := "tr_act_" + orgID
	nextChargeOn := billingstate.ChargeDateFromTime(time.Now().Add(30 * 24 * time.Hour))

	// Claim first (the handler claims before applying).
	if claimed, err := c.ClaimWebhookEvent(ctx, paymentID, billingstate.EventFirstPayment, orgID); err != nil || !claimed {
		t.Fatalf("claim: claimed=%v err=%v", claimed, err)
	}

	// Arm the duplicate-checkout marker (migration 159) the way the checkout
	// handler does — activation must clear it in the same tx.
	if err := c.SetCheckoutPending(ctx, orgID, paymentID); err != nil {
		t.Fatalf("SetCheckoutPending: %v", err)
	}
	// Stamp a historical dunning date (F-A6): payment_failed_at is set-once, and
	// before the fix only a RENEWAL cleared it — an org dunned out years ago and
	// re-subscribing kept the stamp, so its next failure skipped the whole
	// dunning grace window.
	if err := c.SetPaymentFailedAt(ctx, orgID, time.Now().Add(-400*24*time.Hour)); err != nil {
		t.Fatalf("seed payment_failed_at: %v", err)
	}

	err := c.ApplySubscriptionActivation(ctx, SubscriptionActivationInput{
		OrgID:          orgID,
		CustomerID:     "cst_act",
		SubscriptionID: "sub_act",
		PlanID:         "solo",
		Interval:       "month",
		PageviewLimit:  100000,
		NextChargeOn:   nextChargeOn,
		MandateID:      "mdt_1",
		LastPaymentAt:  time.Now(),
		LastPaymentID:  paymentID,
		Invoice: InvoiceMirrorInput{
			ProviderPaymentID: paymentID,
			AmountCents:       1500, VATCents: 315, TotalCents: 1815,
			Currency: "EUR", Status: "paid", DocumentType: "invoice",
			BillingCountry: "BE", VATScenario: "domestic", OdooSyncStatus: billingstate.OdooPending,
		},
		WebhookPaymentID: paymentID,
		WebhookEventType: billingstate.EventFirstPayment,
	})
	if err != nil {
		t.Fatalf("ApplySubscriptionActivation: %v", err)
	}

	ob := mustGetBilling(t, c, orgID)
	if ob.SubscriptionStatus != billingstate.StatusActive {
		t.Errorf("status = %q, want active", ob.SubscriptionStatus)
	}
	if ob.PlanID != "solo" || ob.PageviewLimit != 100000 {
		t.Errorf("plan/limit = %q/%d, want solo/100000", ob.PlanID, ob.PageviewLimit)
	}
	if ob.BillingMandateID != "mdt_1" {
		t.Errorf("mandate = %q, want mdt_1", ob.BillingMandateID)
	}
	if ob.LastPaymentID != paymentID {
		t.Errorf("last_payment_id = %q, want %q", ob.LastPaymentID, paymentID)
	}

	// The settled payment is no longer a pending checkout: the guard must
	// never refuse a customer over a payment that already activated their plan.
	if pendingID, pendingAt, err := c.GetCheckoutPending(ctx, orgID); err != nil {
		t.Fatalf("GetCheckoutPending after activation: %v", err)
	} else if pendingID != "" || pendingAt != nil {
		t.Errorf("checkout pending after activation = (%q, %v), want cleared", pendingID, pendingAt)
	}

	// F-A6: the historical dunning stamp is gone — a fresh first payment resets
	// the dunning grace window instead of inheriting a years-old date.
	if ob2 := mustGetBilling(t, c, orgID); ob2.PaymentFailedAt != nil {
		t.Errorf("payment_failed_at after activation = %v, want NULL (F-A6 dunning-grace reset)", ob2.PaymentFailedAt)
	}

	// Invoice mirror written pending sync.
	mirror, err := c.GetInvoiceMirrorByPaymentID(ctx, paymentID)
	if err != nil || mirror == nil {
		t.Fatalf("mirror lookup: mirror=%v err=%v", mirror, err)
	}
	if mirror.OdooSyncStatus != billingstate.OdooPending {
		t.Errorf("mirror odoo_sync_status = %q, want pending", mirror.OdooSyncStatus)
	}
	if mirror.TotalCents != 1815 {
		t.Errorf("mirror total = %d, want 1815", mirror.TotalCents)
	}

	// Webhook claim marked done.
	var status string
	if err := c.getDB().QueryRowContext(ctx,
		`SELECT status FROM billing_webhook_events WHERE payment_id = $1 AND event_type = $2`,
		paymentID, billingstate.EventFirstPayment).Scan(&status); err != nil {
		t.Fatalf("read claim status: %v", err)
	}
	if status != billingstate.WebhookDone {
		t.Errorf("claim status = %q, want done", status)
	}
}

// ---------- Renewal ----------

func TestBillingApplyRenewal_PlainAdvance(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	orgID := uniqueOrgID(t)
	oldEnd := billingstate.ChargeDateFromTime(time.Now())
	seedBilling(t, c, orgID, "solo", billingstate.StatusPastDue, 100000, oldEnd)
	// Simulate a prior failure that a successful renewal must clear.
	if err := c.SetPaymentFailedAt(ctx, orgID, time.Now().Add(-time.Hour)); err != nil {
		t.Fatalf("seed payment_failed_at: %v", err)
	}
	paymentID := "tr_ren_" + orgID
	newEnd := billingstate.ChargeDateFromTime(oldEnd.StartOfDayUTC().Add(30 * 24 * time.Hour))

	if claimed, err := c.ClaimWebhookEvent(ctx, paymentID, billingstate.EventRenewal, orgID); err != nil || !claimed {
		t.Fatalf("claim: %v", err)
	}
	err := c.ApplyRenewal(ctx, RenewalInput{
		OrgID: orgID, CustomerID: "cst_seed", SubscriptionID: "sub_seed",
		NextChargeOn: newEnd, LastPaymentAt: time.Now(), LastPaymentID: paymentID,
		Invoice: InvoiceMirrorInput{
			ProviderPaymentID: paymentID, AmountCents: 1500, VATCents: 315, TotalCents: 1815,
			Currency: "EUR", Status: "paid", DocumentType: "invoice",
			BillingCountry: "BE", VATScenario: "domestic", OdooSyncStatus: billingstate.OdooPending,
		},
		WebhookPaymentID: paymentID, WebhookEventType: billingstate.EventRenewal,
	})
	if err != nil {
		t.Fatalf("ApplyRenewal: %v", err)
	}

	ob := mustGetBilling(t, c, orgID)
	if ob.SubscriptionStatus != billingstate.StatusActive {
		t.Errorf("status = %q, want active (renewal clears past_due)", ob.SubscriptionStatus)
	}
	if ob.PaymentFailedAt != nil {
		t.Errorf("payment_failed_at = %v, want nil (cleared on renewal)", ob.PaymentFailedAt)
	}
	if !ob.NextChargeOn.Equal(newEnd) {
		t.Errorf("period end = %v, want %v", ob.NextChargeOn, newEnd)
	}
	if ob.PlanID != "solo" {
		t.Errorf("plan = %q, want solo (no pending change)", ob.PlanID)
	}
}

func TestBillingApplyRenewal_AppliesPendingPlan(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	orgID := uniqueOrgID(t)
	seedBilling(t, c, orgID, "business", billingstate.StatusActive, 1000000, billingstate.ChargeDateFromTime(time.Now()))
	// Queue a downgrade to solo at next renewal.
	if err := c.SetPendingPlanChange(ctx, orgID, "solo", 100000, "month"); err != nil {
		t.Fatalf("set pending: %v", err)
	}
	paymentID := "tr_ren_pending_" + orgID
	newEnd := billingstate.ChargeDateFromTime(time.Now().Add(30 * 24 * time.Hour))

	if claimed, err := c.ClaimWebhookEvent(ctx, paymentID, billingstate.EventRenewal, orgID); err != nil || !claimed {
		t.Fatalf("claim: %v", err)
	}
	err := c.ApplyRenewal(ctx, RenewalInput{
		OrgID: orgID, CustomerID: "cst_seed", SubscriptionID: "sub_seed",
		NextChargeOn: newEnd, LastPaymentAt: time.Now(), LastPaymentID: paymentID,
		PendingPlanID: "solo", PendingLimit: 100000, PendingInterval: "month",
		Invoice: InvoiceMirrorInput{
			ProviderPaymentID: paymentID, AmountCents: 1500, VATCents: 315, TotalCents: 1815,
			Currency: "EUR", Status: "paid", DocumentType: "invoice",
			BillingCountry: "BE", VATScenario: "domestic", OdooSyncStatus: billingstate.OdooPending,
		},
		WebhookPaymentID: paymentID, WebhookEventType: billingstate.EventRenewal,
	})
	if err != nil {
		t.Fatalf("ApplyRenewal pending: %v", err)
	}

	ob := mustGetBilling(t, c, orgID)
	if ob.PlanID != "solo" || ob.PageviewLimit != 100000 {
		t.Errorf("plan/limit = %q/%d, want solo/100000 (pending applied)", ob.PlanID, ob.PageviewLimit)
	}
	if ob.PendingPlanID != "" || ob.PendingLimit != 0 || ob.PendingInterval != "" {
		t.Errorf("pending not cleared: plan=%q limit=%d interval=%q", ob.PendingPlanID, ob.PendingLimit, ob.PendingInterval)
	}
	if ob.SubscriptionStatus != billingstate.StatusActive {
		t.Errorf("status = %q, want active", ob.SubscriptionStatus)
	}
}

// ---------- Cancel at period end (clears pending) ----------

func TestBillingApplyCancelAtPeriodEnd_ClearsPending(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	orgID := uniqueOrgID(t)
	seedBilling(t, c, orgID, "solo", billingstate.StatusActive, 100000, billingstate.ChargeDateFromTime(time.Now()))
	if err := c.SetPendingPlanChange(ctx, orgID, "team", 250000, "month"); err != nil {
		t.Fatalf("set pending: %v", err)
	}
	effectiveAt := time.Now().Add(20 * 24 * time.Hour).UTC().Truncate(time.Second)

	if err := c.ApplyCancelAtPeriodEnd(ctx, orgID, effectiveAt); err != nil {
		t.Fatalf("ApplyCancelAtPeriodEnd: %v", err)
	}
	ob := mustGetBilling(t, c, orgID)
	if !ob.CancelAtPeriodEnd {
		t.Error("cancel_at_period_end = false, want true")
	}
	if ob.CancelEffectiveAt == nil || !ob.CancelEffectiveAt.Equal(effectiveAt) {
		t.Errorf("cancel_effective_at = %v, want %v", ob.CancelEffectiveAt, effectiveAt)
	}
	// P1-1: a queued plan change must be cleared so it can't fire alongside cancel.
	if ob.PendingPlanID != "" || ob.PendingLimit != 0 || ob.PendingInterval != "" {
		t.Errorf("pending not cleared: plan=%q limit=%d interval=%q", ob.PendingPlanID, ob.PendingLimit, ob.PendingInterval)
	}
	// Entitlements NOT touched here (the worker applies free at effectiveAt).
	if ob.PlanID != "solo" || ob.SubscriptionStatus != billingstate.StatusActive {
		t.Errorf("entitlements mutated early: plan=%q status=%q", ob.PlanID, ob.SubscriptionStatus)
	}
}

// ---------- Immediate cancel ----------

func TestBillingApplyImmediateCancel(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	orgID := uniqueOrgID(t)
	seedBilling(t, c, orgID, "solo", billingstate.StatusActive, 100000, billingstate.ChargeDateFromTime(time.Now()))
	if err := c.SetPendingPlanChange(ctx, orgID, "team", 250000, "month"); err != nil {
		t.Fatalf("set pending: %v", err)
	}

	if err := c.ApplyImmediateCancel(ctx, orgID, freeTier()); err != nil {
		t.Fatalf("ApplyImmediateCancel: %v", err)
	}
	ob := mustGetBilling(t, c, orgID)
	if ob.SubscriptionStatus != billingstate.StatusCanceled {
		t.Errorf("status = %q, want canceled", ob.SubscriptionStatus)
	}
	if ob.PlanID != "free" || ob.PageviewLimit != 5000 {
		t.Errorf("entitlements = %q/%d, want free/5000", ob.PlanID, ob.PageviewLimit)
	}
	if ob.PendingPlanID != "" || ob.CancelAtPeriodEnd || ob.CancelEffectiveAt != nil {
		t.Errorf("flags not cleared: pending=%q cape=%v cea=%v", ob.PendingPlanID, ob.CancelAtPeriodEnd, ob.CancelEffectiveAt)
	}
}

// ---------- Resume ----------

func TestBillingApplyResume(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	orgID := uniqueOrgID(t)
	seedBilling(t, c, orgID, "solo", billingstate.StatusActive, 100000, billingstate.ChargeDateFromTime(time.Now()))
	effectiveAt := time.Now().Add(10 * 24 * time.Hour).UTC().Truncate(time.Second)
	if err := c.ApplyCancelAtPeriodEnd(ctx, orgID, effectiveAt); err != nil {
		t.Fatalf("pre-cancel: %v", err)
	}

	if err := c.ApplyResume(ctx, orgID, "sub_new"); err != nil {
		t.Fatalf("ApplyResume: %v", err)
	}
	ob := mustGetBilling(t, c, orgID)
	if ob.CancelAtPeriodEnd || ob.CancelEffectiveAt != nil {
		t.Errorf("cancel flags not cleared: cape=%v cea=%v", ob.CancelAtPeriodEnd, ob.CancelEffectiveAt)
	}
	if ob.BillingSubscriptionID != "sub_new" {
		t.Errorf("subscription id = %q, want sub_new", ob.BillingSubscriptionID)
	}
	if ob.SubscriptionStatus != billingstate.StatusActive {
		t.Errorf("status = %q, want active", ob.SubscriptionStatus)
	}
}

// ---------- Payment failure → past_due ----------

func TestBillingApplyPaymentFailure(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	orgID := uniqueOrgID(t)
	seedBilling(t, c, orgID, "solo", billingstate.StatusActive, 100000, billingstate.ChargeDateFromTime(time.Now()))
	paymentID := "tr_fail_" + orgID
	if claimed, err := c.ClaimWebhookEvent(ctx, paymentID, billingstate.EventFailure, orgID); err != nil || !claimed {
		t.Fatalf("claim: %v", err)
	}
	failAt := time.Now().UTC().Truncate(time.Second)

	if err := c.ApplyPaymentFailure(ctx, orgID, failAt, paymentID, billingstate.EventFailure); err != nil {
		t.Fatalf("ApplyPaymentFailure: %v", err)
	}
	ob := mustGetBilling(t, c, orgID)
	if ob.SubscriptionStatus != billingstate.StatusPastDue {
		t.Errorf("status = %q, want past_due", ob.SubscriptionStatus)
	}
	if ob.PaymentFailedAt == nil {
		t.Fatal("payment_failed_at not set")
	}
	// Entitlements kept during the grace window.
	if ob.PlanID != "solo" || ob.PageviewLimit != 100000 {
		t.Errorf("entitlements changed on failure: %q/%d, want solo/100000 (grace)", ob.PlanID, ob.PageviewLimit)
	}

	// Set-once: a second failure must not overwrite the first timestamp.
	first := *ob.PaymentFailedAt
	if err := c.ApplyPaymentFailure(ctx, orgID, failAt.Add(48*time.Hour), "", ""); err != nil {
		t.Fatalf("second ApplyPaymentFailure: %v", err)
	}
	ob2 := mustGetBilling(t, c, orgID)
	if !ob2.PaymentFailedAt.Equal(first) {
		t.Errorf("payment_failed_at overwritten: %v, want set-once %v", ob2.PaymentFailedAt, first)
	}
}

// ---------- Dunning cure: the open amount paid at a card change ----------

// TestBillingApplyDunningCure: a paid open amount cures a past-due team only; a team moved to the free plan, an active
// one and one that chose to cancel at the period's end get nothing restored, while the card, the money and the claim are
// written in every case.
//
// MUTATION CHECK: drop the cancel_at_period_end condition from ApplyDunningCure, and the cancelling team is cured.
func TestBillingApplyDunningCure(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name, status string
		cancelling   bool
		wantApplied  bool
	}{
		{"past_due_is_cured", billingstate.StatusPastDue, false, true},
		{"expired_to_free_is_not_revived", billingstate.StatusCanceled, false, false},
		{"active_has_nothing_open", billingstate.StatusActive, false, false},
		{"past_due_cancelling_at_period_end_is_not_restored", billingstate.StatusPastDue, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orgID := uniqueOrgID(t)
			failedCharge := billingstate.ChargeDateFromTime(time.Now().AddDate(0, 0, -9))
			seedBilling(t, c, orgID, "business", tc.status, 100000, failedCharge)
			if _, err := c.getDB().ExecContext(ctx, `UPDATE organization_billing SET payment_failed_at = NOW() - interval '9 days', cancel_at_period_end = $2
				WHERE organization_id = $1`, orgID, tc.cancelling); err != nil {
				t.Fatalf("seed failure: %v", err)
			}
			paymentID := "tr_cure_" + orgID
			if claimed, err := c.ClaimWebhookEvent(ctx, paymentID, billingstate.EventDunningCure, orgID); err != nil || !claimed {
				t.Fatalf("claim: %v", err)
			}
			paidAt := time.Now().UTC().Truncate(time.Second)
			next := billingstate.ChargeDateFromTime(time.Now().AddDate(0, 0, 21))

			applied, err := c.ApplyDunningCure(ctx, DunningCureInput{
				RenewalInput: RenewalInput{
					OrgID: orgID, CustomerID: "cst_seed", SubscriptionID: "sub_seed",
					NextChargeOn: next, LastPaymentAt: paidAt, LastPaymentID: paymentID,
					Invoice: InvoiceMirrorInput{
						ProviderPaymentID: paymentID, AmountCents: 2000, VATCents: 420, TotalCents: 2420, Currency: "EUR",
						Status: "paid", DocumentType: "invoice", BillingCountry: "BE", OdooSyncStatus: billingstate.OdooPending,
					},
					WebhookPaymentID: paymentID, WebhookEventType: billingstate.EventDunningCure,
				},
				MandateID: "mdt_cure",
			})
			if err != nil {
				t.Fatalf("ApplyDunningCure: %v", err)
			}
			if applied != tc.wantApplied {
				t.Errorf("applied = %v, want %v", applied, tc.wantApplied)
			}
			ob := mustGetBilling(t, c, orgID)
			if tc.wantApplied {
				if ob.SubscriptionStatus != billingstate.StatusActive || ob.PaymentFailedAt != nil {
					t.Errorf("status %q, payment_failed_at %v: want active and cleared", ob.SubscriptionStatus, ob.PaymentFailedAt)
				}
				if !ob.NextChargeOn.Equal(next) || ob.LastPaymentID != paymentID || ob.LastPaymentAt == nil || !ob.LastPaymentAt.Equal(paidAt) {
					t.Errorf("schedule %s, last payment %q at %v: want %s, %q at %v", ob.NextChargeOn, ob.LastPaymentID, ob.LastPaymentAt, next, paymentID, paidAt)
				}
			} else {
				if ob.SubscriptionStatus != tc.status || ob.PaymentFailedAt == nil || !ob.NextChargeOn.Equal(failedCharge) || ob.LastPaymentID == paymentID ||
					ob.CancelAtPeriodEnd != tc.cancelling {
					t.Errorf("row changed although nothing was cured: status %q, failed %v, next %s, last payment %q, cancelling %v",
						ob.SubscriptionStatus, ob.PaymentFailedAt, ob.NextChargeOn, ob.LastPaymentID, ob.CancelAtPeriodEnd)
				}
			}
			// In every case: the card, the money and the claim.
			if ob.BillingMandateID != "mdt_cure" {
				t.Errorf("mandate = %q, want mdt_cure", ob.BillingMandateID)
			}
			if mirror, err := c.GetInvoiceMirrorByPaymentID(ctx, paymentID); err != nil || mirror == nil || mirror.TotalCents != 2420 {
				t.Errorf("invoice mirror: %+v %v", mirror, err)
			}
			if done, err := c.HasCompletedClaim(ctx, paymentID); err != nil || !done {
				t.Errorf("claim completed = %v (%v)", done, err)
			}
		})
	}
}

// ---------- Chargeback ----------

func TestBillingApplyChargeback(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	orgID := uniqueOrgID(t)
	seedBilling(t, c, orgID, "solo", billingstate.StatusActive, 100000, billingstate.ChargeDateFromTime(time.Now()))
	paymentID := "tr_cb_" + orgID
	// Seed an invoice mirror that the chargeback flips to refunded.
	if err := c.UpsertInvoiceMirror(ctx, orgID, paymentID, 1500, 315, 1815, "EUR", "paid", "invoice", "BE", "domestic", billingstate.OdooSynced, nil, nil); err != nil {
		t.Fatalf("seed mirror: %v", err)
	}
	if claimed, err := c.ClaimWebhookEvent(ctx, paymentID, billingstate.EventChargeback, orgID); err != nil || !claimed {
		t.Fatalf("claim: %v", err)
	}

	err := c.ApplyChargeback(ctx, ChargebackInput{
		OrgID: orgID, Free: freeTier(), ChargedBackPaymentID: paymentID,
		WebhookPaymentID: paymentID, WebhookEventType: billingstate.EventChargeback,
	})
	if err != nil {
		t.Fatalf("ApplyChargeback: %v", err)
	}
	ob := mustGetBilling(t, c, orgID)
	if ob.SubscriptionStatus != billingstate.StatusCanceled {
		t.Errorf("status = %q, want canceled", ob.SubscriptionStatus)
	}
	if ob.PlanID != "free" {
		t.Errorf("plan = %q, want free", ob.PlanID)
	}
	// Invoice mirror flagged refunded, amounts preserved.
	mirror, err := c.GetInvoiceMirrorByPaymentID(ctx, paymentID)
	if err != nil || mirror == nil {
		t.Fatalf("mirror lookup: %v", err)
	}
	if mirror.Status != "refunded" {
		t.Errorf("mirror status = %q, want refunded", mirror.Status)
	}
	if mirror.TotalCents != 1815 {
		t.Errorf("mirror amount rewritten to %d, want preserved 1815", mirror.TotalCents)
	}
}

// ---------- Worker: finalize at-period-end cancels ----------

func TestBillingFinalizeCanceledSubscriptions(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	due := uniqueOrgID(t)
	notDue := uniqueOrgID(t)
	seedBilling(t, c, due, "solo", billingstate.StatusActive, 100000, billingstate.ChargeDateFromTime(time.Now()))
	seedBilling(t, c, notDue, "team", billingstate.StatusActive, 250000, billingstate.ChargeDateFromTime(time.Now()))
	// due: effective in the past; notDue: effective in the future.
	if err := c.ApplyCancelAtPeriodEnd(ctx, due, time.Now().Add(-time.Hour)); err != nil {
		t.Fatalf("cancel due: %v", err)
	}
	if err := c.ApplyCancelAtPeriodEnd(ctx, notDue, time.Now().Add(48*time.Hour)); err != nil {
		t.Fatalf("cancel notDue: %v", err)
	}

	affected, err := c.FinalizeCanceledSubscriptions(ctx, time.Now(), freeTier())
	if err != nil {
		t.Fatalf("FinalizeCanceledSubscriptions: %v", err)
	}
	if !containsID(affected, due) {
		t.Errorf("affected %v does not include due org %s", affected, due)
	}
	if containsID(affected, notDue) {
		t.Errorf("affected %v wrongly includes not-yet-due org %s", affected, notDue)
	}
	obDue := mustGetBilling(t, c, due)
	if obDue.SubscriptionStatus != billingstate.StatusCanceled || obDue.PlanID != "free" {
		t.Errorf("due org: status=%q plan=%q, want canceled/free", obDue.SubscriptionStatus, obDue.PlanID)
	}
	obNotDue := mustGetBilling(t, c, notDue)
	if obNotDue.SubscriptionStatus != billingstate.StatusActive {
		t.Errorf("not-due org prematurely canceled: status=%q", obNotDue.SubscriptionStatus)
	}

	// Idempotent: a second run affects nobody (due is no longer flagged).
	again, err := c.FinalizeCanceledSubscriptions(ctx, time.Now(), freeTier())
	if err != nil {
		t.Fatalf("second finalize: %v", err)
	}
	if containsID(again, due) {
		t.Errorf("second finalize re-affected %s, want idempotent no-op", due)
	}
}

// ---------- Worker: expire dunning ----------

func TestBillingExpireDunning(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	expired := uniqueOrgID(t)
	fresh := uniqueOrgID(t)
	seedBilling(t, c, expired, "solo", billingstate.StatusPastDue, 100000, billingstate.ChargeDateFromTime(time.Now()))
	seedBilling(t, c, fresh, "team", billingstate.StatusPastDue, 250000, billingstate.ChargeDateFromTime(time.Now()))
	// expired: failed 20 days ago; fresh: failed 1 hour ago.
	if err := c.SetPaymentFailedAt(ctx, expired, time.Now().Add(-20*24*time.Hour)); err != nil {
		t.Fatalf("seed expired: %v", err)
	}
	if err := c.SetPaymentFailedAt(ctx, fresh, time.Now().Add(-time.Hour)); err != nil {
		t.Fatalf("seed fresh: %v", err)
	}
	cutoff := time.Now().Add(-14 * 24 * time.Hour) // 14-day dunning window

	affected, err := c.ExpireDunning(ctx, cutoff, freeTier())
	if err != nil {
		t.Fatalf("ExpireDunning: %v", err)
	}
	if !containsID(affected, expired) {
		t.Errorf("affected %v missing expired org %s", affected, expired)
	}
	if containsID(affected, fresh) {
		t.Errorf("affected %v wrongly includes still-in-grace org %s", affected, fresh)
	}
	obExpired := mustGetBilling(t, c, expired)
	if obExpired.SubscriptionStatus != billingstate.StatusCanceled || obExpired.PlanID != "free" {
		t.Errorf("expired org: status=%q plan=%q, want canceled/free", obExpired.SubscriptionStatus, obExpired.PlanID)
	}
	obFresh := mustGetBilling(t, c, fresh)
	if obFresh.SubscriptionStatus != billingstate.StatusPastDue {
		t.Errorf("fresh org prematurely canceled: status=%q", obFresh.SubscriptionStatus)
	}
}

// ---------- Odoo sync job store ----------

func TestBillingOdooSyncJobStore(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	orgID := uniqueOrgID(t)
	seedBilling(t, c, orgID, "solo", billingstate.StatusActive, 100000, billingstate.ChargeDateFromTime(time.Now()))
	pending := "tr_pending_" + orgID
	synced := "tr_synced_" + orgID
	// One pending (due), one already synced (must not appear in due list).
	if err := c.UpsertInvoiceMirror(ctx, orgID, pending, 1500, 315, 1815, "EUR", "paid", "invoice", "BE", "domestic", billingstate.OdooPending, nil, nil); err != nil {
		t.Fatalf("seed pending mirror: %v", err)
	}
	if err := c.UpsertInvoiceMirror(ctx, orgID, synced, 1500, 315, 1815, "EUR", "paid", "invoice", "BE", "domestic", billingstate.OdooSynced, nil, nil); err != nil {
		t.Fatalf("seed synced mirror: %v", err)
	}

	// Pins the clock-domain invariant: a fresh pending row carries NO retry
	// schedule. Writing NOW() here would stamp the DATABASE's clock into a column
	// the worker compares against its OWN process clock, so the row would drop out
	// of the due list whenever the postgres pod's clock ran ahead of the worker's.
	fresh, err := c.GetInvoiceMirrorByPaymentID(ctx, pending)
	if err != nil || fresh == nil {
		t.Fatalf("resolve fresh pending mirror: %v", err)
	}
	if fresh.OdooNextAttemptAt != nil {
		t.Errorf("fresh pending next_attempt_at = %v, want nil (NULL = due immediately, clock-independent)", fresh.OdooNextAttemptAt)
	}

	due, err := c.ListInvoicesDueOdooSync(ctx, time.Now(), 50)
	if err != nil {
		t.Fatalf("ListInvoicesDueOdooSync: %v", err)
	}
	if !mirrorInList(due, pending) {
		t.Errorf("due list %v missing pending invoice %s", providerIDs(due), pending)
	}
	if mirrorInList(due, synced) {
		t.Errorf("due list wrongly includes synced invoice %s", synced)
	}

	// Resolve the pending row's id, mark it failed → status failed, attempts++, next scheduled.
	pendingMirror, err := c.GetInvoiceMirrorByPaymentID(ctx, pending)
	if err != nil || pendingMirror == nil {
		t.Fatalf("resolve pending mirror: %v", err)
	}
	if err := c.MarkInvoiceOdooSyncFailed(ctx, pendingMirror.ID, "odoo 500"); err != nil {
		t.Fatalf("MarkInvoiceOdooSyncFailed: %v", err)
	}
	after, err := c.GetInvoiceMirror(ctx, orgID, pendingMirror.ID)
	if err != nil || after == nil {
		t.Fatalf("re-read: %v", err)
	}
	if after.OdooSyncStatus != billingstate.OdooFailed {
		t.Errorf("status = %q, want failed", after.OdooSyncStatus)
	}
	if after.OdooSyncAttempts != 1 {
		t.Errorf("attempts = %d, want 1", after.OdooSyncAttempts)
	}
	if after.OdooSyncLastError != "odoo 500" {
		t.Errorf("last_error = %q, want 'odoo 500'", after.OdooSyncLastError)
	}
	if after.OdooNextAttemptAt == nil || !after.OdooNextAttemptAt.After(time.Now()) {
		t.Errorf("next_attempt_at = %v, want a future time (backoff)", after.OdooNextAttemptAt)
	}

	// Backoff pushes the row out of the immediately-due window.
	dueNow, err := c.ListInvoicesDueOdooSync(ctx, time.Now(), 50)
	if err != nil {
		t.Fatalf("re-list due: %v", err)
	}
	if mirrorInList(dueNow, pending) {
		t.Errorf("failed row still due before its backoff elapses")
	}

	// Mark synced → clears retry bookkeeping and drops out of the due set.
	if err := c.MarkInvoiceOdooSynced(ctx, pendingMirror.ID); err != nil {
		t.Fatalf("MarkInvoiceOdooSynced: %v", err)
	}
	syncedRow, err := c.GetInvoiceMirror(ctx, orgID, pendingMirror.ID)
	if err != nil || syncedRow == nil {
		t.Fatalf("re-read synced: %v", err)
	}
	if syncedRow.OdooSyncStatus != billingstate.OdooSynced {
		t.Errorf("status = %q, want synced", syncedRow.OdooSyncStatus)
	}
	if syncedRow.OdooNextAttemptAt != nil {
		t.Errorf("next_attempt_at = %v, want nil after synced", syncedRow.OdooNextAttemptAt)
	}

	// Email lifecycle is a three-state claim (migration 161, F-A31): claim wins
	// exactly once, complete closes it as sent (stamping the legacy timestamp),
	// and a completed row is never re-claimable.
	claimed, err := c.ClaimInvoiceEmailSend(ctx, pendingMirror.ID)
	if err != nil {
		t.Fatalf("ClaimInvoiceEmailSend: %v", err)
	}
	if !claimed {
		t.Error("first ClaimInvoiceEmailSend should have won the claim")
	}
	claimedRow, err := c.GetInvoiceMirror(ctx, orgID, pendingMirror.ID)
	if err != nil || claimedRow == nil {
		t.Fatalf("re-read claimed: %v", err)
	}
	if claimedRow.InvoiceEmailStatus != "sending" || claimedRow.InvoiceEmailAttempts != 1 {
		t.Errorf("after claim: status=%q attempts=%d, want sending/1", claimedRow.InvoiceEmailStatus, claimedRow.InvoiceEmailAttempts)
	}
	claimed2, err := c.ClaimInvoiceEmailSend(ctx, pendingMirror.ID)
	if err != nil {
		t.Fatalf("second ClaimInvoiceEmailSend: %v", err)
	}
	if claimed2 {
		t.Error("a fresh 'sending' claim must NOT be stealable inside the reclaim window")
	}
	if err := c.CompleteInvoiceEmailSend(ctx, pendingMirror.ID); err != nil {
		t.Fatalf("CompleteInvoiceEmailSend: %v", err)
	}
	emailed, _ := c.GetInvoiceMirror(ctx, orgID, pendingMirror.ID)
	if emailed.InvoiceEmailStatus != "sent" || emailed.InvoiceEmailSentAt == nil {
		t.Errorf("after complete: status=%q sent_at=%v, want sent/non-nil", emailed.InvoiceEmailStatus, emailed.InvoiceEmailSentAt)
	}
	claimed3, err := c.ClaimInvoiceEmailSend(ctx, pendingMirror.ID)
	if err != nil {
		t.Fatalf("post-sent ClaimInvoiceEmailSend: %v", err)
	}
	if claimed3 {
		t.Error("a 'sent' row must never be re-claimable")
	}
}

// TestBillingInvoiceEmailFailedIsReclaimableAndSkipIsTerminal covers the two
// closes that are NOT 'sent': a failed send must be immediately re-claimable
// (the whole point of F-A31 — the old boolean guard made a Relay blip a
// permanent loss), and a durable skip (recipient_unknown/suppressed/no_email)
// must consume the claim forever. Also proves the reclaim window: a 'sending'
// claim whose claimed_at is pushed past the window is stealable.
func TestBillingInvoiceEmailFailedIsReclaimableAndSkipIsTerminal(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	orgID := uniqueOrgID(t)
	seedBilling(t, c, orgID, "solo", billingstate.StatusActive, 100000, billingstate.ChargeDateFromTime(time.Now()))
	seedMirror := func(paymentID string) *InvoiceMirror {
		if err := c.UpsertInvoiceMirror(ctx, orgID, paymentID, 1500, 315, 1815, "EUR", "paid", "invoice", "BE", "domestic", billingstate.OdooSynced, nil, nil); err != nil {
			t.Fatalf("seed mirror %s: %v", paymentID, err)
		}
		m, err := c.GetInvoiceMirrorByPaymentID(ctx, paymentID)
		if err != nil || m == nil {
			t.Fatalf("resolve mirror %s: %v", paymentID, err)
		}
		return m
	}
	mirror := seedMirror("tr_email_a_" + orgID)

	if claimed, err := c.ClaimInvoiceEmailSend(ctx, mirror.ID); err != nil || !claimed {
		t.Fatalf("claim: claimed=%v err=%v", claimed, err)
	}
	if err := c.FailInvoiceEmailSend(ctx, mirror.ID, "relay 500"); err != nil {
		t.Fatalf("fail: %v", err)
	}
	row, _ := c.GetInvoiceMirror(ctx, orgID, mirror.ID)
	if row.InvoiceEmailStatus != "failed" || row.InvoiceEmailLastError != "relay 500" {
		t.Errorf("after fail: status=%q err=%q", row.InvoiceEmailStatus, row.InvoiceEmailLastError)
	}
	claimed, err := c.ClaimInvoiceEmailSend(ctx, mirror.ID)
	if err != nil || !claimed {
		t.Fatalf("a failed row must be immediately re-claimable: claimed=%v err=%v", claimed, err)
	}
	if err := c.SkipInvoiceEmailSend(ctx, mirror.ID, "suppressed"); err != nil {
		t.Fatalf("skip: %v", err)
	}
	if claimed, err := c.ClaimInvoiceEmailSend(ctx, mirror.ID); err != nil || claimed {
		t.Fatalf("a skipped row must never be re-claimable: claimed=%v err=%v", claimed, err)
	}

	// Reclaim window: a second mirror stranded in 'sending' past the window is
	// stealable — a crashed pod delays the email, never wedges it.
	stranded := seedMirror("tr_email_b_" + orgID)
	if claimed, err := c.ClaimInvoiceEmailSend(ctx, stranded.ID); err != nil || !claimed {
		t.Fatalf("stranded claim: claimed=%v err=%v", claimed, err)
	}
	if _, err := c.getDB().ExecContext(ctx,
		`UPDATE invoices SET invoice_email_claimed_at = NOW() - interval '16 minutes' WHERE id = $1`,
		stranded.ID); err != nil {
		t.Fatalf("age the claim: %v", err)
	}
	if claimed, err := c.ClaimInvoiceEmailSend(ctx, stranded.ID); err != nil || !claimed {
		t.Fatalf("a 'sending' claim past the reclaim window must be stealable: claimed=%v err=%v", claimed, err)
	}
}

// ---------- Service period round-trip (migration 110) ----------

func TestBillingInvoiceMirrorPeriodRoundTrip(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	orgID := uniqueOrgID(t)
	seedBilling(t, c, orgID, "solo", billingstate.StatusActive, 100000, billingstate.ChargeDateFromTime(time.Now()))
	paymentID := "tr_period_" + orgID
	start := time.Now().UTC().Truncate(time.Second)
	end := start.AddDate(1, 0, 0)

	// Charge mirror carries both period dates.
	if err := c.UpsertInvoiceMirror(ctx, orgID, paymentID, 1500, 315, 1815, "EUR", "paid", "invoice", "BE", "domestic", billingstate.OdooPending, &start, &end); err != nil {
		t.Fatalf("upsert with period: %v", err)
	}
	got, err := c.GetInvoiceMirrorByPaymentID(ctx, paymentID)
	if err != nil || got == nil {
		t.Fatalf("read back: mirror=%v err=%v", got, err)
	}
	if got.PeriodStart == nil || !got.PeriodStart.Equal(start) {
		t.Errorf("period_start = %v, want %v", got.PeriodStart, start)
	}
	if got.PeriodEnd == nil || !got.PeriodEnd.Equal(end) {
		t.Errorf("period_end = %v, want %v", got.PeriodEnd, end)
	}

	// A later upsert with NULL periods (e.g. a refund/status update on the same row)
	// must NOT clear an already-recorded period (COALESCE(EXCLUDED, existing)).
	if err := c.UpsertInvoiceMirror(ctx, orgID, paymentID, 1500, 315, 1815, "EUR", "refunded", "invoice", "BE", "domestic", billingstate.OdooPending, nil, nil); err != nil {
		t.Fatalf("upsert nil periods: %v", err)
	}
	after, err := c.GetInvoiceMirrorByPaymentID(ctx, paymentID)
	if err != nil || after == nil {
		t.Fatalf("re-read: %v", err)
	}
	if after.PeriodStart == nil || !after.PeriodStart.Equal(start) {
		t.Errorf("period_start cleared by NULL upsert: %v, want preserved %v", after.PeriodStart, start)
	}
	if after.PeriodEnd == nil || !after.PeriodEnd.Equal(end) {
		t.Errorf("period_end cleared by NULL upsert: %v, want preserved %v", after.PeriodEnd, end)
	}
	if after.Status != "refunded" {
		t.Errorf("status = %q, want refunded (the non-period fields still update)", after.Status)
	}

	// A row written with NULL periods stays NULL (refund/credit-note mirror).
	refundID := "tr_period_null_" + orgID
	if err := c.UpsertInvoiceMirror(ctx, orgID, refundID, -1500, -315, -1815, "EUR", "refunded", "credit_note", "BE", "domestic", billingstate.OdooPending, nil, nil); err != nil {
		t.Fatalf("upsert credit note: %v", err)
	}
	cn, err := c.GetInvoiceMirrorByPaymentID(ctx, refundID)
	if err != nil || cn == nil {
		t.Fatalf("read credit note: %v", err)
	}
	if cn.PeriodStart != nil || cn.PeriodEnd != nil {
		t.Errorf("credit-note period = %v/%v, want nil/nil", cn.PeriodStart, cn.PeriodEnd)
	}
}

// ---------- OSS cross-border sum ----------

func TestBillingSumEUB2CCrossBorderRevenue(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	orgID := uniqueOrgID(t)
	seedBilling(t, c, orgID, "solo", billingstate.StatusActive, 100000, billingstate.ChargeDateFromTime(time.Now()))
	year := time.Now().UTC().Year()

	// Cross-border EU B2C domestic-scenario invoices that COUNT:
	//   DE invoice 10000, FR invoice 5000  → +15000
	// A DE credit note of 2000 SUBTRACTS → net 13000.
	// Excluded: BE domestic (home country), US export (non-EU), an eu_reverse_charge
	// row (drops out of the domestic sum), and a prior-year row.
	seed := []struct {
		ref      string
		amount   int
		docType  string
		country  string
		scenario string
		created  time.Time
	}{
		{"oss_de_" + orgID, 10000, "invoice", "DE", "domestic", time.Now()},
		{"oss_fr_" + orgID, 5000, "invoice", "FR", "domestic", time.Now()},
		// Credit notes are stored with a NEGATIVE amount_cents in production; seed
		// it that way so the sum guards the real convention (plain SUM nets it out).
		{"oss_de_cn_" + orgID, -2000, "credit_note", "DE", "domestic", time.Now()},
		{"oss_be_" + orgID, 9999, "invoice", "BE", "domestic", time.Now()},                                     // home country excluded
		{"oss_us_" + orgID, 9999, "invoice", "US", "export", time.Now()},                                       // non-EU excluded
		{"oss_de_rc_" + orgID, 9999, "invoice", "DE", "eu_reverse_charge", time.Now()},                         // reverse charge excluded
		{"oss_old_" + orgID, 9999, "invoice", "DE", "domestic", time.Date(year-1, 6, 1, 0, 0, 0, 0, time.UTC)}, // prior year
	}
	for _, s := range seed {
		if err := c.UpsertInvoiceMirror(ctx, orgID, s.ref, s.amount, 0, s.amount, "EUR", "paid", s.docType, s.country, s.scenario, billingstate.OdooSynced, nil, nil); err != nil {
			t.Fatalf("seed %s: %v", s.ref, err)
		}
		// Force created_at (upsert stamps NOW()); the sum keys on the calendar year.
		if _, err := c.getDB().ExecContext(ctx, `UPDATE invoices SET created_at = $2 WHERE provider_payment_id = $1`, s.ref, s.created); err != nil {
			t.Fatalf("backdate %s: %v", s.ref, err)
		}
	}

	got, err := c.SumEUB2CCrossBorderRevenue(ctx, year)
	if err != nil {
		t.Fatalf("SumEUB2CCrossBorderRevenue: %v", err)
	}
	const want = 10000 + 5000 - 2000 // 13000
	if got != want {
		t.Errorf("cross-border EU B2C sum = %d, want %d", got, want)
	}
}

// ---------- helpers ----------

func containsID(ids []string, id string) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}

func mirrorInList(ms []InvoiceMirror, providerPaymentID string) bool {
	for _, m := range ms {
		if m.ProviderPaymentID == providerPaymentID {
			return true
		}
	}
	return false
}

func providerIDs(ms []InvoiceMirror) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.ProviderPaymentID
	}
	return out
}
