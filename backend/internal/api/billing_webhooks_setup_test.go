//go:build !community

package api

// A team's first confirmed payment passes the setup's plan step (ruling R146, migration 304): the first-payment webhook
// stamps organizations.setup_completed_at with the plan, a redelivery changes nothing, and a team that passed the step
// before paying keeps its stamp. Selected in CI by the integration step's 'Billing' filter, with the other webhook tests.

import (
	"context"
	"database/sql"
	"net/http"
	"testing"
	"time"

	"github.com/VictorAvelar/mollie-api-go/v4/mollie"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/database"
)

// seedWebhookTeam inserts orgID's team row with the given setup stamp (nil: the step not passed) and removes it after
// the test. The other webhook tests' teams have a billing row only.
func seedWebhookTeam(t *testing.T, db *database.Client, orgID string, stamp *time.Time) {
	t.Helper()
	var at any
	if stamp != nil {
		at = *stamp
	}
	if _, err := db.DB().ExecContext(context.Background(), `
		INSERT INTO organizations (id, name, slug, created_at, updated_at, setup_completed_at)
		VALUES ($1, 'Webhook team', $2, NOW(), NOW(), $3)`, orgID, orgID, at); err != nil {
		t.Fatalf("seed the team: %v", err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM organizations WHERE id = $1`, orgID) })
}

// MUST FAIL ON: the first payment's activation not stamping the team; a first payment that moves a stamp the team has.
func TestBillingWebhookFirstPayment_PassesTheSetupStepOnce(t *testing.T) {
	passed := time.Date(2026, 11, 2, 8, 30, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		stamp *time.Time
	}{
		{"a team that has not passed the step", nil},
		{"a team that passed it before paying", &passed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := webhookTestDB(t)
			ctx := context.Background()
			orgID := webhookOrgID(t)
			seedWebhookBilling(t, db, orgID, "free", "", 5000, billing.ChargeDate{})
			seedWebhookTeam(t, db, orgID, tc.stamp)
			paymentID := "tr_setup_" + orgID
			billing.SetMollieClientForTest(&mockMollie{
				getPayment: func(ctx context.Context, id string) (*mollie.Payment, error) {
					return paidFirstPayment(orgID, paymentID), nil
				},
			})
			t.Cleanup(func() { billing.SetMollieClientForTest(nil) })
			router := newWebhookRouter(db)

			// The delivery and a redelivery of the same payment.
			var stamps []sql.NullTime
			for delivery := 1; delivery <= 2; delivery++ {
				if w := postWebhook(router, paymentID); w.Code != http.StatusOK {
					t.Fatalf("delivery %d: code = %d, want 200 (body %s)", delivery, w.Code, w.Body.String())
				}
				var at sql.NullTime
				if err := db.DB().QueryRowContext(ctx, `SELECT setup_completed_at FROM organizations WHERE id = $1`, orgID).Scan(&at); err != nil {
					t.Fatalf("read setup_completed_at: %v", err)
				}
				stamps = append(stamps, at)
			}
			if ob, err := db.GetOrganizationBilling(ctx, orgID); err != nil || ob == nil || ob.SubscriptionStatus != billingstate.StatusActive {
				t.Fatalf("billing after the first payment = %+v, %v; want an active subscription", ob, err)
			}
			first, again := stamps[0], stamps[1]
			if !first.Valid {
				t.Fatal("setup_completed_at is NULL after the team's first confirmed payment")
			}
			if tc.stamp != nil && !first.Time.Equal(*tc.stamp) {
				t.Errorf("the payment moved the stamp of a team that passed the step before: %v, want %v", first.Time, *tc.stamp)
			}
			if !again.Valid || !again.Time.Equal(first.Time) {
				t.Errorf("the redelivery moved the stamp to %v (valid %v), want %v", again.Time, again.Valid, first.Time)
			}
		})
	}
}
