//go:build !community

package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/billingstate"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestBillingOverdueSQLMatchesGo pins the SQL predicate to the Go definition at the
// boundary.
//
// Two definitions of "overdue" now exist — billing.IsScheduleOverdue in Go, and
// database.RenewalOverdueSQLPredicate in the gauge query — and they must agree, or
// PulseBillingRenewalOverdue fires on a population the code does not consider late.
//
// The SQL is also the one place a timezone could sneak back in. Writing
// `next_charge_on::timestamptz` would resolve through the SESSION's TimeZone, so the
// same row would be overdue or not depending on how the connection was configured —
// a schedule re-anchored by a setting, which is precisely the defect class
// (daily_stats, 07-08-2026) this column exists to end. So the agreement is asserted
// against a real database rather than assumed, and the cases straddle the boundary
// in both directions.
//
// This test lives in the EXTERNAL test package deliberately: it needs
// internal/billing, and internal/database must never import it (see
// internal/billingstate's package doc).
//
// MUTATION CHECK: change the predicate's `+ 1` to `+ 0`, or drop the
// `AT TIME ZONE 'UTC'`, and the boundary subtests fail.
func TestBillingOverdueSQLMatchesGo(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()

	// A charge scheduled on this date is due at the end of that day UTC, and overdue
	// once the 36h grace has elapsed — i.e. from ~2026-08-17 11:59:59.999999999Z.
	charge := billingstate.NewChargeDate(2026, time.August, 15)
	graceEnd := charge.DueAt().Add(billing.RenewalGracePeriod)

	orgID := dbtesting.SeedOrg(t, c)
	if _, err := c.DB().ExecContext(ctx, `
		INSERT INTO organization_billing
			(organization_id, billing_customer_id, billing_subscription_id, plan_id,
			 billing_interval, pageview_limit, subscription_status, next_charge_on)
		VALUES ($1, 'cst_pred', 'sub_pred', 'solo', 'month', 100000, 'active', $2)`,
		orgID, charge); err != nil {
		t.Fatalf("seed billing: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.DB().ExecContext(ctx, `DELETE FROM organization_billing WHERE organization_id = $1`, orgID)
	})

	// Scoped to this org so other rows in the shared test database cannot move the answer.
	const q = `SELECT COUNT(*) FROM organization_billing
	           WHERE organization_id = $3
	             AND subscription_status = 'active'
	             AND billing_subscription_id <> ''
	             AND ` + database.RenewalOverdueSQLPredicate

	for _, tc := range []struct {
		name string
		now  time.Time
	}{
		{"midday on the charge date itself", charge.StartOfDayUTC().Add(12 * time.Hour)},
		{"one hour before the grace expires", graceEnd.Add(-time.Hour)},
		{"one minute before the grace expires", graceEnd.Add(-time.Minute)},
		{"one minute after the grace expires", graceEnd.Add(time.Minute)},
		{"one hour after the grace expires", graceEnd.Add(time.Hour)},
		{"a week after", graceEnd.Add(7 * 24 * time.Hour)},
		{"the day before the charge", charge.StartOfDayUTC().Add(-12 * time.Hour)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantGo := billing.IsScheduleOverdue(charge, tc.now)

			var n int
			if err := c.DB().QueryRowContext(ctx, q, tc.now, billing.RenewalGracePeriod.String(), orgID).Scan(&n); err != nil {
				t.Fatalf("query: %v", err)
			}
			gotSQL := n == 1

			if gotSQL != wantGo {
				t.Errorf("at %s: SQL overdue=%v, Go overdue=%v — the two definitions have diverged",
					tc.now.Format(time.RFC3339Nano), gotSQL, wantGo)
			}
		})
	}
}

// TestBillingOverdueIgnoresSessionTimeZone is the specific regression guard for the
// cast that must not be simplified.
//
// A session TimeZone of Pacific/Kiritimati (UTC+14) or Pacific/Midway (UTC-11) would
// shift a DATE→TIMESTAMPTZ cast by most of a day in opposite directions. If the
// predicate ever resolves through the session zone, one of these two runs disagrees
// with the other on a row sitting near the boundary — which is the whole failure
// mode, and is invisible under a UTC-only test.
func TestBillingOverdueIgnoresSessionTimeZone(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()

	charge := billingstate.NewChargeDate(2026, time.August, 15)
	// Sit two hours past the grace boundary: comfortably overdue, but close enough
	// that a ±14h re-anchoring would flip the answer.
	now := charge.DueAt().Add(billing.RenewalGracePeriod).Add(2 * time.Hour)

	orgID := dbtesting.SeedOrg(t, c)
	if _, err := c.DB().ExecContext(ctx, `
		INSERT INTO organization_billing
			(organization_id, billing_customer_id, billing_subscription_id, plan_id,
			 billing_interval, pageview_limit, subscription_status, next_charge_on)
		VALUES ($1, 'cst_tz', 'sub_tz', 'solo', 'month', 100000, 'active', $2)`,
		orgID, charge); err != nil {
		t.Fatalf("seed billing: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.DB().ExecContext(ctx, `DELETE FROM organization_billing WHERE organization_id = $1`, orgID)
	})

	const q = `SELECT COUNT(*) FROM organization_billing
	           WHERE organization_id = $3 AND ` + database.RenewalOverdueSQLPredicate

	want := billing.IsScheduleOverdue(charge, now)
	for _, zone := range []string{"UTC", "Pacific/Kiritimati", "Pacific/Midway", "Europe/Brussels"} {
		t.Run(zone, func(t *testing.T) {
			conn, err := c.DB().Conn(ctx)
			if err != nil {
				t.Fatalf("conn: %v", err)
			}
			defer func() { _ = conn.Close() }()

			if _, err := conn.ExecContext(ctx, "SET TIME ZONE '"+zone+"'"); err != nil {
				t.Fatalf("set time zone %s: %v", zone, err)
			}
			var n int
			if err := conn.QueryRowContext(ctx, q, now, billing.RenewalGracePeriod.String(), orgID).Scan(&n); err != nil {
				t.Fatalf("query under %s: %v", zone, err)
			}
			if got := n == 1; got != want {
				t.Errorf("session TimeZone %s changed the answer: overdue=%v, want %v — the predicate is resolving through the session zone",
					zone, got, want)
			}
		})
	}
}
