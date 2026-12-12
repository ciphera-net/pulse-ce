//go:build !community

package api

// Divergence-seam batch (ruled P2, F-A8/F-A28/F-A29 + the F-A25 renewal
// assertion). Names carry "Billing" for the -run 'Billing' CI selector.

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/VictorAvelar/mollie-api-go/v4/mollie"
	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

func divergenceCount(t *testing.T) float64 {
	t.Helper()
	var m dto.Metric
	if err := metrics.BillingStateDivergence.(prometheus.Metric).Write(&m); err != nil {
		t.Fatalf("read divergence counter: %v", err)
	}
	return m.GetCounter().GetValue()
}

// ---------- F-A8: redeliveries converge on ONE subscription ----------

func TestBillingWebhookFirstPaymentReclaim_CancelsOrphanBeforeRecreating(t *testing.T) {
	// A prior attempt created a Mollie subscription, recorded it (migration
	// 160), and failed its local apply. The redelivery must cancel that orphan
	// and end with exactly ONE live subscription — the old shape minted one
	// more per retry, every one of them charging the mandate.
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	seedWebhookBilling(t, db, orgID, "free", "", 5000, billing.ChargeDate{})
	paymentID := "tr_reclaim_" + orgID

	// Simulate the failed prior attempt exactly as the handler records it.
	if claimed, err := db.ClaimWebhookEvent(ctx, paymentID, billingstate.EventFirstPayment, orgID); err != nil || !claimed {
		t.Fatalf("prior-attempt claim: %v claimed=%v", err, claimed)
	}
	if err := db.RecordWebhookCreatedSubscription(ctx, paymentID, billingstate.EventFirstPayment, "sub_orphan_1"); err != nil {
		t.Fatalf("record orphan: %v", err)
	}
	if err := db.FailWebhookEvent(ctx, paymentID, billingstate.EventFirstPayment, "apply failed (mollie sub sub_orphan_1)"); err != nil {
		t.Fatalf("fail claim: %v", err)
	}

	canceled := []string{}
	mock := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			return paidFirstPayment(orgID, paymentID), nil
		},
		cancelSubscription: func(ctx context.Context, customerID, subscriptionID string) error {
			canceled = append(canceled, subscriptionID)
			return nil
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("redelivery: code = %d (%s), want 200", w.Code, w.Body.String())
	}
	if len(canceled) != 1 || canceled[0] != "sub_orphan_1" {
		t.Errorf("canceled = %v, want exactly [sub_orphan_1] — the orphan from the failed attempt", canceled)
	}
	if mock.subCreateCount != 1 {
		t.Errorf("subscriptions created on redelivery = %d, want 1", mock.subCreateCount)
	}
	ob, err := db.GetOrganizationBilling(ctx, orgID)
	if err != nil || ob == nil || ob.SubscriptionStatus != billingstate.StatusActive {
		t.Fatalf("activation did not land: ob=%+v err=%v", ob, err)
	}
	// The NEW sub id (the mock's sub_mock) is recorded on the claim row too.
	if rec, _ := db.GetWebhookCreatedSubscription(ctx, paymentID, billingstate.EventFirstPayment); rec != "sub_mock" {
		t.Errorf("recorded sub after success = %q, want sub_mock", rec)
	}
}

// ---------- F-A25/A29: a charge from a foreign subscription steers nothing ----------

func TestBillingWebhookRenewalFromForeignSub_BooksMoneySteersNothing(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	nextCharge := billing.ChargeDateFromTime(time.Now().Add(10 * 24 * time.Hour))
	seedWebhookBilling(t, db, orgID, "solo", billingstate.StatusActive, 10000, nextCharge)
	// Give the org a pending downgrade — the F-A13 landmine this must NOT apply.
	if _, err := db.GetDB().ExecContext(ctx,
		`UPDATE organization_billing SET pending_plan_id='solo', pending_limit=10000, pending_interval='month' WHERE organization_id=$1`, orgID); err != nil {
		t.Fatalf("seed pending: %v", err)
	}
	paymentID := "tr_foreign_" + orgID
	div0 := divergenceCount(t)

	mock := &mockMollie{
		getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
			p := &mollie.Payment{
				ID:       paymentID,
				Status:   "paid",
				Amount:   &mollie.Amount{Currency: "EUR", Value: "8.47"},
				Metadata: map[string]interface{}{"org_id": orgID},
			}
			p.SubscriptionID = "sub_SOMEONE_ELSE" // ≠ stored sub_wh
			p.CustomerID = "cst_wh"
			now := time.Now()
			p.PaidAt = &now
			return p, nil
		},
	}
	billing.SetMollieClientForTest(mock)
	t.Cleanup(func() { billing.SetMollieClientForTest(nil) })

	if w := postWebhook(newWebhookRouter(db), paymentID); w.Code != http.StatusOK {
		t.Fatalf("foreign-sub charge: code = %d (%s), want 200 — the money is real", w.Code, w.Body.String())
	}

	// Money booked…
	mirror, err := db.GetInvoiceMirrorByPaymentID(ctx, paymentID)
	if err != nil || mirror == nil || mirror.TotalCents != 847 {
		t.Fatalf("mirror = %+v err=%v, want an 847-cent booking", mirror, err)
	}
	// …but NOTHING steered: schedule intact, pending change NOT applied, the
	// stored sub id NOT repointed (F-A13: an orphan's charge used to apply a
	// scheduled downgrade a cycle early and adopt the dead sub).
	ob, err := db.GetOrganizationBilling(ctx, orgID)
	if err != nil || ob == nil {
		t.Fatalf("get billing: %v", err)
	}
	if ob.BillingSubscriptionID != "sub_wh" {
		t.Errorf("stored sub = %q, want untouched sub_wh", ob.BillingSubscriptionID)
	}
	if ob.PendingPlanID == "" {
		t.Error("pending plan change was APPLIED by a foreign sub's charge (the F-A13 early-downgrade)")
	}
	if ob.NextChargeOn.String() != nextCharge.String() {
		t.Errorf("next_charge_on = %s, want untouched %s", ob.NextChargeOn.String(), nextCharge.String())
	}
	if got := divergenceCount(t) - div0; got != 1 {
		t.Errorf("divergence counter delta = %v, want 1", got)
	}
	t.Cleanup(func() {
		_, _ = db.GetDB().ExecContext(ctx, `DELETE FROM billing_webhook_events WHERE payment_id = $1`, paymentID)
	})
}

// ---------- F-A29: failClaimWithSub counts divergence from attempt 1 ----------

func TestBillingFailClaimWithSub_CountsDivergence(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	orgID := webhookOrgID(t)
	paymentID := "tr_orphsig_" + orgID
	if claimed, err := db.ClaimWebhookEvent(ctx, paymentID, billingstate.EventFirstPayment, orgID); err != nil || !claimed {
		t.Fatalf("claim: %v claimed=%v", err, claimed)
	}
	t.Cleanup(func() {
		_, _ = db.GetDB().ExecContext(ctx, `DELETE FROM billing_webhook_events WHERE payment_id = $1`, paymentID)
	})
	div0 := divergenceCount(t)
	deps := webhookDeps{db: db}
	deps.failClaimWithSub(ctx, paymentID, billingstate.EventFirstPayment, orgID, "sub_orphaned", fmt.Errorf("apply failed"))
	if got := divergenceCount(t) - div0; got != 1 {
		t.Errorf("divergence delta on attempt 1 = %v, want 1 — attempts 1-2 used to produce no signal anywhere (F-A29)", got)
	}
}
