//go:build !community

package database

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/billingstate"
)

// upgradePaymentText is a row's upgrade_payment_id as a test message words it: the payment named, or "none" (nil).
func upgradePaymentText(p *string) string {
	if p == nil {
		return "none"
	}
	return *p
}

// TestBillingUpgradePaymentNoneIsNull: since migration 329, NULL is upgrade_payment_id's "no payment named" (R92), the
// second of the two steps migration 327 began. The column defaults to NULL and refuses the empty string, a row reads nil for none,
// and every statement that writes "none" (the reset every pending-change write carries, the claim of a retry, the
// schedule of the next) writes NULL, which the reads and the compare-and-sets that ask for "none" then take.
//
// MUTATION CHECK: drop the CHECK from migration 329 and the empty string is accepted; read the column through COALESCE
// in billingSelectColumns again and the row reads a payment named "" (not nil); write the empty string in
// upgradeRetryResetSet, ClaimUpgradeRetry or ScheduleUpgradeRetry and that write fails on the CHECK; ask for the empty
// string instead of IS NULL in RecordUpgradePayment or ReleaseUpgradeRetry and that compare-and-set refuses the row.
func TestBillingUpgradePaymentNoneIsNull(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	due := now.Add(-time.Hour)
	next := billingstate.ChargeDateFromTime(now.Add(15 * 24 * time.Hour))

	var nullable string
	var def sql.NullString
	if err := c.getDB().QueryRowContext(ctx, `SELECT is_nullable, column_default FROM information_schema.columns
		WHERE table_name = 'organization_billing' AND column_name = 'upgrade_payment_id'`).Scan(&nullable, &def); err != nil {
		t.Fatalf("read the column: %v", err)
	}
	if nullable != "YES" || (def.Valid && def.String != "NULL" && !strings.HasPrefix(def.String, "NULL::")) {
		t.Fatalf("upgrade_payment_id: nullable %s, default %q; want YES and NULL (migration 329)", nullable, def.String)
	}

	// isNull reads the column itself, under the Go field: NULL, never ''.
	isNull := func(orgID string) bool {
		t.Helper()
		var v sql.NullString
		if err := c.getDB().QueryRowContext(ctx, `SELECT upgrade_payment_id FROM organization_billing WHERE organization_id = $1`,
			orgID).Scan(&v); err != nil {
			t.Fatalf("read upgrade_payment_id: %v", err)
		}
		return !v.Valid
	}

	// A new row names no payment, as NULL, and reads nil.
	orgID := uniqueOrgID(t)
	seedBilling(t, c, orgID, "business", billingstate.StatusActive, 100000, next)
	if !isNull(orgID) {
		t.Fatal("a new billing row's upgrade_payment_id is not NULL")
	}
	if ob := mustGetBilling(t, c, orgID); ob.UpgradePaymentID != nil {
		t.Fatalf("a row with no payment named reads %s, want nil", upgradePaymentText(ob.UpgradePaymentID))
	}

	// The CHECK refuses the sentinel.
	_, err := c.getDB().ExecContext(ctx, `UPDATE organization_billing SET upgrade_payment_id = '' WHERE organization_id = $1`, orgID)
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) || pqErr.Code != "23514" {
		t.Fatalf("writing '' to upgrade_payment_id: err %v; want check_violation (23514)", err)
	}

	// The claim of a retry writes NULL; the record names the charge; the schedule of the next retry writes NULL again;
	// the release takes a row naming none.
	seedUpgradeRetry(t, c, orgID, 0, &due, "")
	if ok, err := c.ClaimUpgradeRetry(ctx, upgradeClaim(orgID, 0, now)); err != nil || !ok {
		t.Fatalf("claim = %v (%v), want claimed", ok, err)
	}
	if !isNull(orgID) {
		t.Fatal("after the claim: upgrade_payment_id is not NULL")
	}
	if ok, err := c.RecordUpgradePayment(ctx, orgID, 1, "tr_none_"+orgID); err != nil || !ok {
		t.Fatalf("record = %v (%v), want recorded on a row naming none", ok, err)
	}
	if ob := mustGetBilling(t, c, orgID); upgradePaymentText(ob.UpgradePaymentID) != "tr_none_"+orgID {
		t.Fatalf("after the record the row names %s", upgradePaymentText(ob.UpgradePaymentID))
	}
	if ok, err := c.ScheduleUpgradeRetry(ctx, UpgradeRetrySchedule{OrgID: orgID, Retries: 1, PaymentID: "tr_none_" + orgID,
		DueAt: now.Add(24 * time.Hour)}); err != nil || !ok {
		t.Fatalf("schedule = %v (%v), want scheduled", ok, err)
	}
	if !isNull(orgID) {
		t.Fatal("after the schedule: upgrade_payment_id is not NULL")
	}
	// A failure Mollie never named a payment for is taken while none is named.
	if ok, err := c.ScheduleUpgradeRetry(ctx, UpgradeRetrySchedule{OrgID: orgID, Retries: 1, PaymentID: "",
		DueAt: now.Add(48 * time.Hour)}); err != nil || !ok {
		t.Fatalf("schedule after a charge Mollie never named = %v (%v), want scheduled", ok, err)
	}
	if ok, err := c.ReleaseUpgradeRetry(ctx, orgID, 1, due); err != nil || !ok {
		t.Fatalf("release = %v (%v), want released on a row naming none", ok, err)
	}

	// The reset every pending-change write carries writes NULL.
	seedUpgradeRetry(t, c, orgID, 2, nil, "tr_reset_"+orgID)
	if err := c.ClearPendingPlanChange(ctx, orgID); err != nil {
		t.Fatalf("clear the pending change: %v", err)
	}
	if !isNull(orgID) {
		t.Fatal("after clearing the pending change: upgrade_payment_id is not NULL")
	}
	if ob := mustGetBilling(t, c, orgID); ob.UpgradePaymentID != nil || ob.UpgradeRetries != 0 || ob.UpgradeRetryAt != nil {
		t.Fatalf("after clearing the pending change: payment %s, retries %d, retry_at %v; want reset",
			upgradePaymentText(ob.UpgradePaymentID), ob.UpgradeRetries, ob.UpgradeRetryAt)
	}
}

// TestBillingMigration329TurnsTheSentinelIntoNull applies the committed migration 329 to a table holding the state 327
// left (the empty string as the default and for none, no CHECK), inside a transaction that is rolled back: every empty
// string becomes NULL, a named payment stays, the default is NULL and the CHECK refuses the empty string. Its rollback
// file then restores 327's state: NULL back to the empty string, which is the default again, and no CHECK.
//
// MUTATION CHECK: drop the UPDATE from the migration and it fails on its own CHECK; drop the CHECK and the empty string
// is accepted after it; drop the rollback's UPDATE and the NULL row stays NULL.
func TestBillingMigration329TurnsTheSentinelIntoNull(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	next := billingstate.ChargeDateFromTime(time.Now().UTC().Add(15 * 24 * time.Hour))
	read := func(name string) string {
		t.Helper()
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return string(b)
	}
	up := read("../../migrations/329_billing_upgrade_payment_id_null_for_none.sql")
	down := read("../../migrations/rollback/329_rollback_billing_upgrade_payment_id_null_for_none.sql")
	if i, j := strings.Index(up, "SET LOCAL lock_timeout = '5s';"), strings.Index(up, "ALTER TABLE"); i < 0 || i > j {
		t.Fatal("migration 329: the lock_timeout must be set before the first ALTER TABLE")
	}

	none, named := uniqueOrgID(t), uniqueOrgID(t)
	seedBilling(t, c, none, "business", billingstate.StatusActive, 100000, next)
	seedBilling(t, c, named, "business", billingstate.StatusActive, 100000, next)

	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	exec := func(what, q string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	value := func(orgID string) sql.NullString {
		t.Helper()
		var v sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT upgrade_payment_id FROM organization_billing WHERE organization_id = $1`, orgID).Scan(&v); err != nil {
			t.Fatalf("read upgrade_payment_id: %v", err)
		}
		return v
	}
	columnDefault := func() string {
		t.Helper()
		var d sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT column_default FROM information_schema.columns
			WHERE table_name = 'organization_billing' AND column_name = 'upgrade_payment_id'`).Scan(&d); err != nil {
			t.Fatalf("read the default: %v", err)
		}
		return d.String
	}
	refusesEmpty := func() bool {
		t.Helper()
		if _, err := tx.ExecContext(ctx, `SAVEPOINT probe`); err != nil {
			t.Fatal(err)
		}
		_, err := tx.ExecContext(ctx, `UPDATE organization_billing SET upgrade_payment_id = '' WHERE organization_id = $1`, none)
		if _, rerr := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT probe`); rerr != nil {
			t.Fatal(rerr)
		}
		var pqErr *pq.Error
		return errors.As(err, &pqErr) && pqErr.Code == "23514"
	}

	// The state 327 left: no CHECK, DEFAULT '', '' for none.
	exec("undo 329", `ALTER TABLE organization_billing DROP CONSTRAINT organization_billing_upgrade_payment_id_not_empty`)
	exec("327's default", `ALTER TABLE organization_billing ALTER COLUMN upgrade_payment_id SET DEFAULT ''`)
	exec("'' for none", `UPDATE organization_billing SET upgrade_payment_id = '' WHERE organization_id = $1`, none)
	exec("a payment named", `UPDATE organization_billing SET upgrade_payment_id = 'tr_named' WHERE organization_id = $1`, named)

	exec("migration 329", up)
	if v := value(none); v.Valid {
		t.Errorf("after 329: the row that held '' holds %q, want NULL", v.String)
	}
	if v := value(named); !v.Valid || v.String != "tr_named" {
		t.Errorf("after 329: the named payment reads %v, want tr_named kept", v)
	}
	if d := columnDefault(); d != "" && d != "NULL" && !strings.HasPrefix(d, "NULL::") {
		t.Errorf("after 329: default %q, want NULL", d)
	}
	if !refusesEmpty() {
		t.Error("after 329: '' is accepted; want the CHECK to refuse it")
	}

	exec("rollback 329", down)
	if v := value(none); !v.Valid || v.String != "" {
		t.Errorf("after the rollback: the row naming none holds %v, want '' (327's none)", v)
	}
	if v := value(named); !v.Valid || v.String != "tr_named" {
		t.Errorf("after the rollback: the named payment reads %v, want tr_named kept", v)
	}
	if d := columnDefault(); d != "''::text" {
		t.Errorf("after the rollback: default %q, want '' (as 301 had it)", d)
	}
	if refusesEmpty() {
		t.Error("after the rollback: '' is still refused; want the CHECK gone")
	}
}
