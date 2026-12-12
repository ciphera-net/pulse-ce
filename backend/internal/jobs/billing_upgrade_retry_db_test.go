//go:build !community

package jobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
)

// The billing pass's upgrade retries against the real SQL (TEST_DATABASE_URL; selected in CI by
// ci/selectors/test/integration/internal/jobs/billing-upgrade-retries.txt). Mollie is the in-memory retryMollie of
// billing_upgrade_retry_test.go.

func upgradeRetryTestDB(t *testing.T) *database.Client {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping the upgrade retry integration test")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return database.NewClientFromDB(db)
}

var upgradeRetryOrgCounter int

// seedDueUpgradeRetry inserts a team on Business 100,000 monthly with a failed upgrade to Business 250,000 monthly
// whose retry is due an hour before now; set adjusts the row (SQL SET list) before the test runs. Returns its org id
// and Mollie customer id.
func seedDueUpgradeRetry(t *testing.T, db *database.Client, now time.Time, set string) (string, string) {
	t.Helper()
	ctx := context.Background()
	upgradeRetryOrgCounter++
	orgID := fmt.Sprintf("00000000-0000-4000-c000-%012x", upgradeRetryOrgCounter)
	customerID := "cst_ur_" + orgID[len(orgID)-6:]
	if _, err := db.GetDB().ExecContext(ctx, `
		INSERT INTO organization_billing
			(organization_id, billing_customer_id, billing_subscription_id, billing_mandate_id, plan_id, billing_interval,
			 pageview_limit, subscription_status, next_charge_on, billing_country, pending_plan_id, pending_limit,
			 pending_interval, upgrade_retries, upgrade_retry_at, created_at, updated_at)
		VALUES ($1, $2, 'sub_ur', 'mdt_ur', 'business', 'month', 100000, 'active', $3, 'BE', 'business', 250000, 'month',
			0, $4, NOW(), NOW())`,
		orgID, customerID, billing.ChargeDateFromTime(now.Add(15*24*time.Hour)), now.Add(-time.Hour)); err != nil {
		t.Fatalf("seed: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.GetDB().ExecContext(ctx, `DELETE FROM organization_billing WHERE organization_id = $1`, orgID)
	})
	if set != "" {
		if _, err := db.GetDB().ExecContext(ctx, `UPDATE organization_billing SET `+set+` WHERE organization_id = $1`, orgID); err != nil {
			t.Fatalf("seed %q: %v", set, err)
		}
	}
	return orgID, customerID
}

func chargesFor(m *retryMollie, customerID string) int {
	n := 0
	for _, c := range m.charges {
		if c.customerID == customerID {
			n++
		}
	}
	return n
}

func runUpgradeRetryPass(db *database.Client, m *retryMollie, now time.Time) {
	retryUpgradeCharges(context.Background(), db, m, &config.Config{PulseAppURL: "https://pulse.test"}, now, func() time.Time { return now })
}

func mustRow(t *testing.T, db *database.Client, orgID string) *database.OrganizationBilling {
	t.Helper()
	ob, err := db.GetOrganizationBilling(context.Background(), orgID)
	if err != nil || ob == nil {
		t.Fatalf("read %s: %v %v", orgID, ob, err)
	}
	return ob
}

// TestBillingUpgradeRetryPassChargesADueTeamOnce: a due retry is claimed, charged once and its payment recorded; the
// passes after it charge nothing more.
func TestBillingUpgradeRetryPassChargesADueTeamOnce(t *testing.T) {
	db := upgradeRetryTestDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	orgID, customerID := seedDueUpgradeRetry(t, db, now, "")
	var log []string
	m := &retryMollie{log: &log}

	runUpgradeRetryPass(db, m, now)
	runUpgradeRetryPass(db, m, now.Add(30*time.Minute))
	runUpgradeRetryPass(db, m, now.Add(2*time.Hour))

	if n := chargesFor(m, customerID); n != 1 {
		t.Fatalf("charges = %d, want 1 (log %v)", n, log)
	}
	ob := mustRow(t, db, orgID)
	if ob.UpgradeRetries != 1 || ob.UpgradeRetryAt != nil || ob.UpgradePaymentID == nil {
		t.Errorf("after the charge: retries %d, retry_at %v, payment %s; want 1, nothing due, the charge recorded",
			ob.UpgradeRetries, ob.UpgradeRetryAt, upgradePaymentText(ob.UpgradePaymentID))
	}
	if ob.PlanID != "business" || ob.PageviewLimit != 100000 || ob.PendingLimit != 250000 {
		t.Errorf("plan %s/%d pending %d: want the plan and the pending upgrade kept until the charge is paid", ob.PlanID, ob.PageviewLimit, ob.PendingLimit)
	}
	for _, c := range m.charges {
		if c.customerID == customerID && (c.mandateID != "mdt_ur" || c.metadata["type"] != billing.PaymentTypeProrationUpgrade || c.metadata["org_id"] != orgID) {
			t.Errorf("charge = %+v, want the stored mandate and the upgrade's metadata", c)
		}
	}
}

// TestBillingUpgradeRetryPassChargesNoOneItMustNot: a past-due team waits untouched; a cancelled or cancelling team,
// or one with no mandate, has its pending upgrade dropped; a row with retry state and no pending change has the state
// reset. None is charged.
func TestBillingUpgradeRetryPassChargesNoOneItMustNot(t *testing.T) {
	db := upgradeRetryTestDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	var log []string
	m := &retryMollie{log: &log}
	cases := []struct {
		name, set   string
		pendingKept bool
		retryKept   bool
	}{
		{"past due", "subscription_status = 'past_due'", true, true},
		{"cancelled", "subscription_status = 'canceled'", false, false},
		{"cancelling", "cancel_at_period_end = TRUE", false, false},
		{"no mandate", "billing_mandate_id = ''", false, false},
		{"no pending change", "pending_plan_id = '', pending_limit = 0, pending_interval = ''", false, false},
	}
	type seeded struct{ org, customer string }
	rows := make([]seeded, len(cases))
	for i, tc := range cases {
		org, customer := seedDueUpgradeRetry(t, db, now, tc.set)
		rows[i] = seeded{org, customer}
	}
	runUpgradeRetryPass(db, m, now)
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if n := chargesFor(m, rows[i].customer); n != 0 {
				t.Fatalf("charged %d times, want never", n)
			}
			ob := mustRow(t, db, rows[i].org)
			if got := ob.PendingPlanID != ""; got != tc.pendingKept {
				t.Errorf("pending kept = %v, want %v", got, tc.pendingKept)
			}
			if got := ob.UpgradeRetryAt != nil; got != tc.retryKept {
				t.Errorf("retry kept = %v, want %v", got, tc.retryKept)
			}
		})
	}
}

// TestBillingUpgradeRetryPassMollieDownGivesTheClaimBack: the charge could not be created at Mollie: the claim is
// given back in SQL, the retry not counted and due at the next pass.
func TestBillingUpgradeRetryPassMollieDownGivesTheClaimBack(t *testing.T) {
	db := upgradeRetryTestDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	orgID, customerID := seedDueUpgradeRetry(t, db, now, "upgrade_retries = 2")
	var log []string
	m := &retryMollie{log: &log, createErr: errors.New("mollie create recurring payment: http_error: connection refused")}

	runUpgradeRetryPass(db, m, now)

	if n := chargesFor(m, customerID); n != 1 {
		t.Fatalf("charges asked for = %d, want 1", n)
	}
	ob := mustRow(t, db, orgID)
	if ob.UpgradeRetries != 2 || ob.UpgradeRetryAt == nil || !ob.UpgradeRetryAt.Equal(now) || ob.UpgradePaymentID != nil {
		t.Errorf("after Mollie failed: retries %d, retry_at %v, payment %s; want 2 (not counted), due at %s, none",
			ob.UpgradeRetries, ob.UpgradeRetryAt, upgradePaymentText(ob.UpgradePaymentID), now)
	}
	if ob.SubscriptionStatus != billingstate.StatusActive || ob.PendingLimit != 250000 {
		t.Errorf("status %q pending %d: want the team and its upgrade as they were", ob.SubscriptionStatus, ob.PendingLimit)
	}
}
