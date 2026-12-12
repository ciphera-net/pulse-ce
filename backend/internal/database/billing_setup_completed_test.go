//go:build !community

package database

// A team's first confirmed payment passes the setup's plan step (ruling R146, migration 304): a paying team has chosen
// its plan. ApplySubscriptionActivation stamps organizations.setup_completed_at in the transaction that changes the
// plan, so an activation that rolls back records nothing, and a stamp that is there stays. Selected in CI by the
// integration step's TestBilling prefix (and named in ci/selectors/test/integration/internal/database/setup-completed-at.txt).

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/billingstate"
)

// seedSetupTeam inserts orgID's team row with no setup stamp and removes it after the test. The other billing tests'
// teams have a billing row only; the stamp lives on the team.
func seedSetupTeam(t *testing.T, c *Client, orgID string) {
	t.Helper()
	ctx := context.Background()
	if _, err := c.getDB().ExecContext(ctx, `
		INSERT INTO organizations (id, name, slug, created_at, updated_at) VALUES ($1, 'Plan step', $2, NOW(), NOW())`,
		orgID, orgID); err != nil {
		t.Fatalf("seed the team: %v", err)
	}
	t.Cleanup(func() { _, _ = c.getDB().ExecContext(ctx, `DELETE FROM organizations WHERE id = $1`, orgID) })
}

func setupStamp(t *testing.T, c *Client, orgID string) sql.NullTime {
	t.Helper()
	var at sql.NullTime
	if err := c.getDB().QueryRowContext(context.Background(),
		`SELECT setup_completed_at FROM organizations WHERE id = $1`, orgID).Scan(&at); err != nil {
		t.Fatalf("read setup_completed_at: %v", err)
	}
	return at
}

// MUST FAIL ON: the activation not stamping the team; the stamp written outside the activation's transaction (it
// would outlive the activation that failed); a stamp that a later first payment moves.
func TestBillingApplySubscriptionActivation_RecordsTheSetupStepInItsTransaction(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	orgID := uuid.New().String()
	seedBilling(t, c, orgID, "free", "", 5000, billingstate.ChargeDate{})
	seedSetupTeam(t, c, orgID)

	// activate claims paymentID and applies its activation as the webhook does; invoiceStatus is the invoice
	// mirror's status, which the invoices table checks.
	activate := func(paymentID, invoiceStatus string) error {
		t.Helper()
		if claimed, err := c.ClaimWebhookEvent(ctx, paymentID, billingstate.EventFirstPayment, orgID); err != nil || !claimed {
			t.Fatalf("claim %s: claimed=%v err=%v", paymentID, claimed, err)
		}
		return c.ApplySubscriptionActivation(ctx, SubscriptionActivationInput{
			OrgID: orgID, CustomerID: "cst_setup", SubscriptionID: "sub_" + paymentID,
			PlanID: "business", Interval: "month", PageviewLimit: 100000,
			NextChargeOn: billingstate.ChargeDateFromTime(time.Now().Add(30 * 24 * time.Hour)),
			MandateID:    "mdt_setup", LastPaymentAt: time.Now(), LastPaymentID: paymentID,
			Invoice: InvoiceMirrorInput{
				ProviderPaymentID: paymentID, AmountCents: 1500, VATCents: 315, TotalCents: 1815,
				Currency: "EUR", Status: invoiceStatus, DocumentType: "invoice",
				BillingCountry: "BE", VATScenario: "domestic", OdooSyncStatus: billingstate.OdooPending,
			},
			WebhookPaymentID: paymentID, WebhookEventType: billingstate.EventFirstPayment,
		})
	}

	// An activation that fails at the invoice mirror, after the plan change, records nothing: not the plan, not the
	// plan step.
	if err := activate("tr_setup_refused_"+orgID, "settled"); err == nil {
		t.Fatal("an activation whose invoice mirror the database refuses succeeded")
	}
	if got := setupStamp(t, c, orgID); got.Valid {
		t.Fatalf("setup_completed_at = %v after an activation that rolled back, want NULL: the stamp is outside its transaction", got.Time)
	}
	if ob := mustGetBilling(t, c, orgID); ob.PlanID != "free" {
		t.Fatalf("plan = %q after an activation that rolled back, want free", ob.PlanID)
	}

	// The confirmed payment stamps the team, with the plan.
	if err := activate("tr_setup_paid_"+orgID, "paid"); err != nil {
		t.Fatalf("ApplySubscriptionActivation: %v", err)
	}
	if got := setupStamp(t, c, orgID); !got.Valid {
		t.Fatal("setup_completed_at is NULL after the team's first confirmed payment")
	}
	if ob := mustGetBilling(t, c, orgID); ob.PlanID != "business" || ob.SubscriptionStatus != billingstate.StatusActive {
		t.Fatalf("plan = %q (%q) after the confirmed payment, want business (active)", ob.PlanID, ob.SubscriptionStatus)
	}

	// A later first payment (the team subscribes again) keeps the stamp it has.
	passed := time.Date(2026, 11, 2, 8, 30, 0, 0, time.UTC)
	if _, err := c.getDB().ExecContext(ctx, `UPDATE organizations SET setup_completed_at = $2 WHERE id = $1`, orgID, passed); err != nil {
		t.Fatal(err)
	}
	if err := activate("tr_setup_again_"+orgID, "paid"); err != nil {
		t.Fatalf("ApplySubscriptionActivation again: %v", err)
	}
	if got := setupStamp(t, c, orgID); !got.Valid || !got.Time.Equal(passed) {
		t.Errorf("setup_completed_at = %v (valid %v) after a later first payment, want the stamp it had, %v", got.Time, got.Valid, passed)
	}
}
