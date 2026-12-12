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

// Migration 142 split "this manual grant ends" out of "Mollie will charge here".
// These tests hold that split in place. The one that matters most is
// TestGrantIsUnreachableFromTheRenewalOverduePredicate: it is RED on the pre-142
// code, where AdminGrantPlan wrote the grant's end date into next_charge_on.
//
// ⚠️ Boundary instants are chosen to be MICROSECOND-CLEAN. ChargeDate.DueAt()
// carries 999999999ns; lib/pq rounds that up to the next microsecond on the way into
// Postgres, so an assertion sitting exactly on DueAt would compare a rounded SQL
// answer against an unrounded Go one and fail on Linux while passing on macOS, whose
// time.Now() is microsecond-granular anyway. Every case below sits at least a minute
// off the boundary, or on a start-of-day instant that has no sub-second component.

// seedGrant inserts one organization_billing row and returns the org id.
func seedGrant(t *testing.T, c *database.Client, cols grantRow) string {
	t.Helper()
	ctx := context.Background()
	orgID := dbtesting.SeedOrg(t, c)
	if _, err := c.DB().ExecContext(ctx, `
		INSERT INTO organization_billing
			(organization_id, billing_customer_id, billing_subscription_id, plan_id,
			 billing_interval, pageview_limit, subscription_status, last_payment_id,
			 next_charge_on, grant_expires_on)
		VALUES ($1, $2, $3, $4, 'month', 100000, $5, $6, $7, $8)`,
		orgID, cols.customerID, cols.subscriptionID, cols.planID, cols.status,
		cols.lastPaymentID, cols.nextChargeOn, cols.grantExpiresOn); err != nil {
		t.Fatalf("seed billing row: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.DB().ExecContext(ctx, `DELETE FROM organization_billing WHERE organization_id = $1`, orgID)
	})
	return orgID
}

type grantRow struct {
	planID         string
	status         string
	customerID     string
	subscriptionID string
	lastPaymentID  string
	nextChargeOn   billingstate.ChargeDate
	grantExpiresOn billingstate.ChargeDate
}

// TestGrantExpiredSQLMatchesGo pins database.GrantExpiredSQLPredicate to
// billing.IsGrantExpired at the boundary, the same way the renewal predicate is
// pinned to IsScheduleOverdue.
//
// MUTATION CHECK: change the predicate's `+ 1` to `+ 0` and the two "last day of the
// grant" cases fail — a grant would expire at the START of its final day, silently
// cutting every grant a day short.
func TestGrantExpiredSQLMatchesGo(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()

	expires := billingstate.NewChargeDate(2027, time.April, 27)
	lastDay := expires.StartOfDayUTC()
	firstDayAfter := lastDay.AddDate(0, 0, 1)

	orgID := seedGrant(t, c, grantRow{
		planID: "pioneer", status: "active", grantExpiresOn: expires,
	})

	const q = `SELECT COUNT(*) FROM organization_billing
	           WHERE organization_id = $2 AND ` + database.GrantExpiredSQLPredicate

	for _, tc := range []struct {
		name string
		now  time.Time
	}{
		{"a month before the grant ends", lastDay.AddDate(0, -1, 0)},
		{"the morning of the last day", lastDay.Add(9 * time.Hour)},
		{"one minute before the last day ends", firstDayAfter.Add(-time.Minute)},
		{"midnight starting the day after", firstDayAfter},
		{"one minute into the day after", firstDayAfter.Add(time.Minute)},
		{"a week after", firstDayAfter.AddDate(0, 0, 7)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantGo := billing.IsGrantExpired(expires, tc.now)

			var n int
			if err := c.DB().QueryRowContext(ctx, q, tc.now, orgID).Scan(&n); err != nil {
				t.Fatalf("query: %v", err)
			}
			if gotSQL := n == 1; gotSQL != wantGo {
				t.Errorf("at %s: SQL expired=%v, Go expired=%v — the two definitions have diverged",
					tc.now.Format(time.RFC3339Nano), gotSQL, wantGo)
			}
		})
	}
}

// TestGrantExpiredIgnoresSessionTimeZone is the regression guard for the cast that
// must not be simplified to `grant_expires_on::timestamptz`.
//
// Proven necessary rather than assumed: measured on Postgres 16, the naive cast of
// 2027-04-27 00:00:00+00 resolves to 2027-04-26 under Pacific/Midway and 2027-04-27
// under UTC. A grant would expire a day early or late depending on how the pooled
// connection happened to be configured — the daily_stats defect class, in a column
// that governs a customer's entitlement.
func TestGrantExpiredIgnoresSessionTimeZone(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()

	expires := billingstate.NewChargeDate(2027, time.April, 27)
	// Two hours into the first day after the grant: expired, but close enough to the
	// boundary that a ±14h re-anchoring flips the answer.
	now := expires.StartOfDayUTC().AddDate(0, 0, 1).Add(2 * time.Hour)

	orgID := seedGrant(t, c, grantRow{
		planID: "pioneer", status: "active", grantExpiresOn: expires,
	})

	const q = `SELECT COUNT(*) FROM organization_billing
	           WHERE organization_id = $2 AND ` + database.GrantExpiredSQLPredicate

	want := billing.IsGrantExpired(expires, now)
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
			if err := conn.QueryRowContext(ctx, q, now, orgID).Scan(&n); err != nil {
				t.Fatalf("query under %s: %v", zone, err)
			}
			if got := n == 1; got != want {
				t.Errorf("session TimeZone %s changed the answer: expired=%v, want %v — the predicate is resolving through the session zone",
					zone, got, want)
			}
		})
	}
}

// TestGrantIsUnreachableFromTheRenewalOverduePredicate is the reason migration 142
// exists.
//
// The org modelled here is production's 2c1f74ec: a manual grant that carries
// CHARGEBEE-era provider ids from before the Mollie migration. Those ids are
// non-empty, so CountRenewalOverdue's `billing_subscription_id <> ”` guard does NOT
// exclude it — the guard was only ever excluding the OTHER grant, the one whose ids
// happen to be blank.
//
// Before 142, AdminGrantPlan wrote the grant's end date into next_charge_on. Once
// that date passed, this org satisfied every clause of the renewal-overdue predicate
// and fed PulseBillingRenewalOverdue — a CRITICAL page — for a charge that was never
// going to happen, on an org that owes nothing.
//
// 🔴 RED on the pre-142 code. The grant is created by calling the REAL grant path
// rather than by seeding the row it happens to produce today, so the test measures
// what an operator granting a plan actually causes. Point AdminGrantPlan back at
// next_charge_on and this fails: the org appears in the count.
//
// The assertion runs against the real CountRenewalOverdue rather than a scoped copy
// of its SQL, so a future edit to that query is covered too. It compares a delta
// rather than an absolute, because the test database is shared.
func TestGrantIsUnreachableFromTheRenewalOverduePredicate(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()

	expires := billingstate.NewChargeDate(2027, time.April, 27)
	longAfter := expires.StartOfDayUTC().AddDate(0, 0, 30)

	// An org shaped like production's 2c1f74ec BEFORE the grant is applied:
	// Chargebee-era provider ids, no payment, no schedule.
	orgID := seedGrant(t, c, grantRow{
		planID: "free", status: "active",
		customerID:     "BTLiH9VHollYO19Zn", // Chargebee-era, NOT a cst_ id
		subscriptionID: "BTca68VHolleO197M", // non-empty: passes the <> '' guard
	})

	before, err := c.CountRenewalOverdue(ctx, longAfter, billing.RenewalGracePeriod)
	if err != nil {
		t.Fatalf("baseline count: %v", err)
	}

	if err := c.AdminGrantPlan(ctx, orgID, "pioneer", "month", 100000, expires); err != nil {
		t.Fatalf("AdminGrantPlan: %v", err)
	}

	after, err := c.CountRenewalOverdue(ctx, longAfter, billing.RenewalGracePeriod)
	if err != nil {
		t.Fatalf("count after granting: %v", err)
	}
	if after != before {
		t.Errorf("granting a plan changed renewal-overdue from %d to %d — the grant path is writing the column the charge predicate reads", before, after)
	}
}

// TestCountExpiredGrantsPopulation checks the detector counts the right rows and,
// just as importantly, does not count the wrong ones. A monitor narrower or wider
// than its subject has burned this codebase repeatedly, so each exclusion is a named
// case rather than an implicit consequence of the WHERE clause.
func TestCountExpiredGrantsPopulation(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()

	past := billingstate.NewChargeDate(2020, time.January, 31)
	future := billingstate.NewChargeDate(2099, time.January, 31)
	now := time.Date(2026, time.August, 16, 12, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name  string
		row   grantRow
		count bool
	}{
		{
			name:  "an active grant past its end date",
			row:   grantRow{planID: "pioneer", status: "active", grantExpiresOn: past},
			count: true,
		},
		{
			name:  "an active grant with a Chargebee-era subscription id",
			row:   grantRow{planID: "pioneer", status: "active", customerID: "BTLiH9VHollYO19Zn", subscriptionID: "BTca68VHolleO197M", grantExpiresOn: past},
			count: true,
		},
		{
			name:  "a grant that has not run out yet",
			row:   grantRow{planID: "pioneer", status: "active", grantExpiresOn: future},
			count: false,
		},
		{
			name:  "a perpetual grant with no end date",
			row:   grantRow{planID: "pioneer", status: "active"},
			count: false,
		},
		{
			// The grant date is NOT destroyed when an org starts paying — see the
			// rollback file. So the detector has to exclude it on the schedule, not
			// on the absence of a historical grant date.
			name:  "an org that now pays, carrying its old grant date",
			row:   grantRow{planID: "solo", status: "active", customerID: "cst_x", subscriptionID: "sub_x", lastPaymentID: "tr_x", nextChargeOn: billingstate.NewChargeDate(2026, time.September, 15), grantExpiresOn: past},
			count: false,
		},
		{
			name:  "a canceled org whose grant lapsed",
			row:   grantRow{planID: "free", status: "canceled", grantExpiresOn: past},
			count: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, err := c.CountExpiredGrants(ctx, now)
			if err != nil {
				t.Fatalf("count before: %v", err)
			}
			seedGrant(t, c, tc.row)
			got, err := c.CountExpiredGrants(ctx, now)
			if err != nil {
				t.Fatalf("count after: %v", err)
			}
			want := base
			if tc.count {
				want++
			}
			if got != want {
				t.Errorf("count = %d, want %d (row should be counted: %v)", got, want, tc.count)
			}
		})
	}
}

// TestAdminGrantPlanWritesGrantExpiryNotChargeDate is the direct regression on the
// write path, and it asserts BOTH halves: the grant date lands in grant_expires_on,
// AND next_charge_on is left exactly as it was.
//
// The second half is not decoration. Clearing next_charge_on would have been the
// obvious way to keep grants out of the renewal predicate, and it is wrong: if the
// org carries a live Mollie subscription, that subscription still charges, and
// blanking our record of when would make the reconciler's schedule-refresh look like
// a correction rather than the restoration of a value we destroyed.
func TestAdminGrantPlanWritesGrantExpiryNotChargeDate(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()

	existingCharge := billingstate.NewChargeDate(2026, time.September, 15)
	grantEnd := billingstate.NewChargeDate(2027, time.April, 27)

	orgID := seedGrant(t, c, grantRow{
		planID: "solo", status: "active",
		customerID: "cst_live", subscriptionID: "sub_live", lastPaymentID: "tr_live",
		nextChargeOn: existingCharge,
	})

	if err := c.AdminGrantPlan(ctx, orgID, "pioneer", "month", 100000, grantEnd); err != nil {
		t.Fatalf("AdminGrantPlan: %v", err)
	}

	row, err := c.GetOrganizationBilling(ctx, orgID)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if row == nil {
		t.Fatal("billing row vanished")
	}
	if !row.GrantExpiresOn.Equal(grantEnd) {
		t.Errorf("grant_expires_on = %q, want %q", row.GrantExpiresOn.String(), grantEnd.String())
	}
	if !row.NextChargeOn.Equal(existingCharge) {
		t.Errorf("next_charge_on = %q, want it untouched at %q — granting a plan is a statement about entitlement, not about money movement",
			row.NextChargeOn.String(), existingCharge.String())
	}
	if row.PlanID != "pioneer" || row.PageviewLimit != 100000 {
		t.Errorf("entitlement not applied: plan=%q limit=%d", row.PlanID, row.PageviewLimit)
	}
}

// TestGrantExpiresOnRoundTripsThroughTheReadPath guards the write-only-column trap:
// a column present in an INSERT/UPDATE but missing from billingSelectColumns or
// scanBillingRow is written forever and never read back, and every consumer sees the
// zero value. That has already happened once in this codebase on the sites table.
//
// It exercises BOTH read paths, because they are separate hand-maintained column
// lists that have drifted apart before: GetOrganizationBilling (billingSelectColumns
// + scanBillingRow) and ListOrganizationBilling (its own inline SELECT and scan).
func TestGrantExpiresOnRoundTripsThroughTheReadPath(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()

	expires := billingstate.NewChargeDate(2027, time.April, 27)
	orgID := seedGrant(t, c, grantRow{planID: "pioneer", status: "active", grantExpiresOn: expires})

	single, err := c.GetOrganizationBilling(ctx, orgID)
	if err != nil {
		t.Fatalf("GetOrganizationBilling: %v", err)
	}
	if single == nil || !single.GrantExpiresOn.Equal(expires) {
		t.Errorf("GetOrganizationBilling: grant_expires_on = %q, want %q — the column is write-only through this path",
			single.GrantExpiresOn.String(), expires.String())
	}

	list, err := c.ListOrganizationBilling(ctx)
	if err != nil {
		t.Fatalf("ListOrganizationBilling: %v", err)
	}
	var found bool
	for _, b := range list {
		if b.OrganizationID != orgID {
			continue
		}
		found = true
		if !b.GrantExpiresOn.Equal(expires) {
			t.Errorf("ListOrganizationBilling: grant_expires_on = %q, want %q — the admin listing's inline SELECT has drifted from billingSelectColumns",
				b.GrantExpiresOn.String(), expires.String())
		}
	}
	if !found {
		t.Errorf("seeded org %s missing from ListOrganizationBilling", orgID)
	}
}
