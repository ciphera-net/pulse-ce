//go:build !community

package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/VictorAvelar/mollie-api-go/v4/mollie"
	"github.com/ciphera/pulse-backend/internal/billing"
)

// TestBillingWebhookMarksAFailedCheckout: a first payment that fails, expires or is cancelled at Mollie marks the
// team's open checkout as failed when it is the payment the checkout marker names, so the page the person returns to
// says so at once (billing audit 06-12-2026, fault 9). It changes nothing else on the team, and another payment's
// failure marks nothing.
func TestBillingWebhookMarksAFailedCheckout(t *testing.T) {
	db := webhookTestDB(t)
	ctx := context.Background()
	deps := webhookDeps{db: db}
	for _, status := range []string{"failed", "expired", "canceled"} {
		t.Run(status, func(t *testing.T) {
			orgID := webhookOrgID(t)
			seedWebhookBilling(t, db, orgID, "free", "", 10000, billing.ChargeDate{})
			paymentID := "tr_checkout_" + status + "_" + strings.ReplaceAll(orgID, "-", "")
			if err := db.SetCheckoutPending(ctx, orgID, paymentID); err != nil {
				t.Fatalf("SetCheckoutPending: %v", err)
			}
			read := func() (failedAt *time.Time, marker, plan, subStatus string) {
				t.Helper()
				b, err := db.GetOrganizationBilling(ctx, orgID)
				if err != nil || b == nil {
					t.Fatalf("GetOrganizationBilling = (%v, %v)", b, err)
				}
				id, _, err := db.GetCheckoutPending(ctx, orgID)
				if err != nil {
					t.Fatalf("GetCheckoutPending: %v", err)
				}
				return b.CheckoutFailedAt, id, b.PlanID, b.SubscriptionStatus
			}

			// Another payment's failure first (an older checkout, a payment-method check): nothing marked.
			other := &mollie.Payment{ID: "tr_other_" + status, Status: status}
			other.SequenceType = mollie.FirstSequence
			if code, _ := deps.route(ctx, other, map[string]string{}, orgID); code != http.StatusOK {
				t.Fatalf("route(other) = %d, want 200", code)
			}
			if failedAt, marker, _, _ := read(); failedAt != nil || marker != paymentID {
				t.Fatalf("after another payment's %s: failed_at %v, marker %q; want nil, %q", status, failedAt, marker, paymentID)
			}

			p := &mollie.Payment{ID: paymentID, Status: status}
			p.SequenceType = mollie.FirstSequence
			code, reason := deps.route(ctx, p, map[string]string{}, orgID)
			if code != http.StatusOK {
				t.Fatalf("route = %d, want 200", code)
			}
			want := ignoreUnsuccessful
			if status == "canceled" {
				want = ignoreCanceled
			}
			if reason != want {
				t.Errorf("route's reason = %q, want %q", reason, want)
			}
			failedAt, marker, plan, subStatus := read()
			if failedAt == nil {
				t.Fatalf("after the checkout payment %s: checkout_failed_at is nil, want the time of the failure", status)
			}
			if marker != "" {
				t.Errorf("after the mark the checkout marker = %q, want cleared", marker)
			}
			if plan != "free" || subStatus != "" {
				t.Errorf("the plan moved: plan %q, status %q; want free, \"\"", plan, subStatus)
			}
		})
	}
}
