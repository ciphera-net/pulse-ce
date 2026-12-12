//go:build !community

package database

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/billingstate"
)

// DB-backed tests for the billing-observability aggregate queries (design §2):
// the invoice/balance backlog counts + oldest-age, the subscription-status count,
// and the renewal-overdue count. Gated on TEST_DATABASE_URL via billingTxTestDB
// (see billing_tx_test.go); self-skips when unset.
//
// The subscription/renewal counts are whole-table aggregates, so those tests
// assert on the DELTA around a controlled seed rather than absolute totals — a
// shared test DB may already hold rows.

// backdateInvoiceCreatedAt rewinds an invoice mirror's created_at so oldest-age is
// deterministic (UpsertInvoiceMirror always stamps created_at = NOW()).
func backdateInvoiceCreatedAt(t *testing.T, c *Client, orgID, providerPaymentID string, d time.Duration) {
	t.Helper()
	_, err := c.getDB().ExecContext(context.Background(),
		`UPDATE invoices SET created_at = NOW() - $2::interval WHERE org_id = $1 AND provider_payment_id = $3`,
		orgID, fmtInterval(d), providerPaymentID)
	if err != nil {
		t.Fatalf("backdate invoice created_at: %v", err)
	}
}

// fmtInterval renders a Duration as a Postgres interval literal in seconds.
func fmtInterval(d time.Duration) string {
	return fmtFloatSeconds(d.Seconds()) + " seconds"
}

func fmtFloatSeconds(s float64) string {
	// Whole-second precision is plenty for these age assertions.
	return itoaPad(int(s))
}

// ---------- Invoice backlog ----------

func TestCountInvoicesByOdooSyncStatus(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	orgID := uniqueOrgID(t)
	seedBilling(t, c, orgID, "pro", "active", 100000, billingstate.ChargeDateFromTime(time.Now().Add(720*time.Hour)))

	// Two pending, one failed, one synced (synced must not be counted).
	if err := c.UpsertInvoiceMirror(ctx, orgID, "pay_pend_1", 1000, 0, 1000, "EUR", "paid", "invoice", "BE", "domestic", billingstate.OdooPending, nil, nil); err != nil {
		t.Fatalf("seed pending 1: %v", err)
	}
	if err := c.UpsertInvoiceMirror(ctx, orgID, "pay_pend_2", 1000, 0, 1000, "EUR", "paid", "invoice", "BE", "domestic", billingstate.OdooPending, nil, nil); err != nil {
		t.Fatalf("seed pending 2: %v", err)
	}
	if err := c.UpsertInvoiceMirror(ctx, orgID, "pay_fail_1", 1000, 0, 1000, "EUR", "paid", "invoice", "BE", "domestic", billingstate.OdooPending, nil, nil); err != nil {
		t.Fatalf("seed failed 1: %v", err)
	}
	if err := c.UpsertInvoiceMirror(ctx, orgID, "pay_sync_1", 1000, 0, 1000, "EUR", "paid", "invoice", "BE", "domestic", billingstate.OdooSynced, nil, nil); err != nil {
		t.Fatalf("seed synced 1: %v", err)
	}
	// Move pay_fail_1 to failed via the failure path.
	fail := mustInvoiceID(t, c, orgID, "pay_fail_1")
	if err := c.MarkInvoiceOdooSyncFailed(ctx, fail, "boom"); err != nil {
		t.Fatalf("mark failed: %v", err)
	}

	// Baseline before seed is impossible to isolate on a shared table, so this test
	// scopes by counting only THIS org's rows via a direct comparison query and
	// asserts the helper's totals are at least our seeded contribution.
	got, err := c.CountInvoicesByOdooSyncStatus(ctx)
	if err != nil {
		t.Fatalf("CountInvoicesByOdooSyncStatus: %v", err)
	}
	// The map must always carry both keys (zero-filled) so a drained state resets.
	if _, ok := got["pending"]; !ok {
		t.Error("result missing zero-filled 'pending' key")
	}
	if _, ok := got["failed"]; !ok {
		t.Error("result missing zero-filled 'failed' key")
	}

	// Scoped assertion: this org contributed exactly 2 pending + 1 failed.
	pend := scopedCount(t, c, orgID, "pending")
	failed := scopedCount(t, c, orgID, "failed")
	synced := scopedCount(t, c, orgID, "synced")
	if pend != 2 {
		t.Errorf("org pending = %d, want 2", pend)
	}
	if failed != 1 {
		t.Errorf("org failed = %d, want 1", failed)
	}
	if synced != 1 {
		t.Errorf("org synced = %d, want 1 (must not appear in backlog)", synced)
	}
	// Whole-table totals must be >= our contribution and never include synced.
	if got["pending"] < 2 || got["failed"] < 1 {
		t.Errorf("whole-table backlog too small: %+v, want >= pending:2 failed:1", got)
	}
}

func TestOldestPendingOdooSyncAge(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	orgID := uniqueOrgID(t)
	seedBilling(t, c, orgID, "pro", "active", 100000, billingstate.ChargeDateFromTime(time.Now().Add(720*time.Hour)))

	// Empty-queue behaviour cannot be asserted on a shared table (other orgs may
	// have backlog), so this test asserts the age is AT LEAST our oldest row's age.
	if err := c.UpsertInvoiceMirror(ctx, orgID, "pay_old", 1000, 0, 1000, "EUR", "paid", "invoice", "BE", "domestic", billingstate.OdooPending, nil, nil); err != nil {
		t.Fatalf("seed old: %v", err)
	}
	backdateInvoiceCreatedAt(t, c, orgID, "pay_old", 3*time.Hour)

	age, err := c.OldestPendingOdooSyncAge(ctx)
	if err != nil {
		t.Fatalf("OldestPendingOdooSyncAge: %v", err)
	}
	if age < 3*time.Hour-2*time.Minute {
		t.Errorf("oldest age = %v, want >= ~3h (our backdated row)", age)
	}
}

// ---------- Balance backlog ----------

func TestCountBalanceTxBySyncStatus(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	bal := "bal_agg_" + uniqueTail()
	pend := "baltr_agg_pend_" + uniqueTail()
	fail := "baltr_agg_fail_" + uniqueTail()
	sync := "baltr_agg_sync_" + uniqueTail()
	skip := "baltr_agg_skip_" + uniqueTail()
	seedBalanceTxCleanup(t, c, pend, fail, sync, skip)

	at := time.Now().UTC().Truncate(time.Second)
	if _, err := c.UpsertMollieBalanceTransactions(ctx, []MollieBalanceTransaction{
		{ID: pend, BalanceID: bal, Type: "movement", AmountCents: 1, Currency: "EUR", TransactionAt: at},
		{ID: fail, BalanceID: bal, Type: "movement", AmountCents: 2, Currency: "EUR", TransactionAt: at},
		{ID: sync, BalanceID: bal, Type: "movement", AmountCents: 3, Currency: "EUR", TransactionAt: at},
		{ID: skip, BalanceID: bal, Type: "movement", AmountCents: 4, Currency: "EUR", TransactionAt: at},
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := c.MarkBalanceTxFailed(ctx, fail, "boom"); err != nil {
		t.Fatalf("mark failed: %v", err)
	}
	if err := c.MarkBalanceTxSynced(ctx, sync, "1"); err != nil {
		t.Fatalf("mark synced: %v", err)
	}
	if err := c.MarkBalanceTxSkipped(ctx, skip, "MOL1 missing"); err != nil {
		t.Fatalf("mark skipped: %v", err)
	}

	got, err := c.CountBalanceTxBySyncStatus(ctx)
	if err != nil {
		t.Fatalf("CountBalanceTxBySyncStatus: %v", err)
	}
	if _, ok := got["pending"]; !ok {
		t.Error("result missing zero-filled 'pending' key")
	}
	if _, ok := got["failed"]; !ok {
		t.Error("result missing zero-filled 'failed' key")
	}
	// Synced and skipped must not be counted as backlog: only our pending+failed
	// contribute. Whole-table totals must reflect at least our 1 pending + 1 failed.
	if got["pending"] < 1 || got["failed"] < 1 {
		t.Errorf("backlog too small: %+v, want >= pending:1 failed:1", got)
	}
	// A skipped/synced state key must never leak into the reported map.
	if _, ok := got["skipped"]; ok {
		t.Error("skipped must not appear in the backlog map")
	}
	if _, ok := got["synced"]; ok {
		t.Error("synced must not appear in the backlog map")
	}
}

func TestOldestPendingBalanceTxAge(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	bal := "bal_age_" + uniqueTail()
	old := "baltr_age_old_" + uniqueTail()
	seedBalanceTxCleanup(t, c, old)

	if _, err := c.UpsertMollieBalanceTransactions(ctx, []MollieBalanceTransaction{
		{ID: old, BalanceID: bal, Type: "movement", AmountCents: 1, Currency: "EUR", TransactionAt: time.Now().UTC()},
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// Backdate created_at directly (upsert stamps NOW()).
	if _, err := c.getDB().ExecContext(ctx,
		`UPDATE mollie_balance_transactions SET created_at = NOW() - INTERVAL '5 hours' WHERE id = $1`, old); err != nil {
		t.Fatalf("backdate: %v", err)
	}

	age, err := c.OldestPendingBalanceTxAge(ctx)
	if err != nil {
		t.Fatalf("OldestPendingBalanceTxAge: %v", err)
	}
	if age < 5*time.Hour-2*time.Minute {
		t.Errorf("oldest balance age = %v, want >= ~5h", age)
	}
}

// ---------- Subscriptions ----------

func TestCountOrgSubscriptionsByStatus(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()

	before, err := c.CountOrgSubscriptionsByStatus(ctx)
	if err != nil {
		t.Fatalf("baseline count: %v", err)
	}
	// The map must always carry every CHECK-constrained status zero-filled.
	for _, s := range []string{"none", "active", "trialing", "past_due", "canceled"} {
		if _, ok := before[s]; !ok {
			t.Errorf("baseline map missing zero-filled %q key", s)
		}
	}

	// Seed one active, one past_due, one trialing, one empty-status (→ none).
	future := time.Now().Add(720 * time.Hour)
	orgActive := uniqueOrgID(t)
	orgPast := uniqueOrgID(t)
	orgTrial := uniqueOrgID(t)
	orgNone := uniqueOrgID(t)
	seedBilling(t, c, orgActive, "pro", "active", 100000, billingstate.ChargeDateFromTime(future))
	seedBilling(t, c, orgPast, "pro", "past_due", 100000, billingstate.ChargeDateFromTime(future))
	seedBilling(t, c, orgTrial, "pro", "trialing", 100000, billingstate.ChargeDateFromTime(future))
	seedBilling(t, c, orgNone, "free", "", 5000, billingstate.ChargeDateFromTime(future))

	after, err := c.CountOrgSubscriptionsByStatus(ctx)
	if err != nil {
		t.Fatalf("after count: %v", err)
	}
	if d := after["active"] - before["active"]; d != 1 {
		t.Errorf("active delta = %d, want 1", d)
	}
	if d := after["past_due"] - before["past_due"]; d != 1 {
		t.Errorf("past_due delta = %d, want 1", d)
	}
	if d := after["trialing"] - before["trialing"]; d != 1 {
		t.Errorf("trialing delta = %d, want 1", d)
	}
	// The empty-string status is remapped to 'none'.
	if d := after["none"] - before["none"]; d != 1 {
		t.Errorf("none delta = %d, want 1 (empty status remapped)", d)
	}
	// No empty-string key must leak through.
	if _, ok := after[""]; ok {
		t.Error("empty-string status leaked into the map (must remap to 'none')")
	}
}

func TestCountRenewalOverdue(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC()

	before, err := c.CountRenewalOverdue(ctx, now, renewalOverdueGraceTest)
	if err != nil {
		t.Fatalf("baseline overdue: %v", err)
	}

	// Overdue: active + has Mollie sub + a charge date whose day ended well over the grace ago.
	orgOverdue := uniqueOrgID(t)
	seedBilling(t, c, orgOverdue, "pro", "active", 100000, billingstate.ChargeDateFromTime(now.Add(-96*time.Hour)))
	// Not overdue — charge date in the future.
	orgFuture := uniqueOrgID(t)
	seedBilling(t, c, orgFuture, "pro", "active", 100000, billingstate.ChargeDateFromTime(now.Add(720*time.Hour)))
	// Not overdue — past_due status (not active), even though the date is old.
	orgPast := uniqueOrgID(t)
	seedBilling(t, c, orgPast, "pro", "past_due", 100000, billingstate.ChargeDateFromTime(now.Add(-96*time.Hour)))
	// Not overdue — active + old date but NO Mollie subscription id (a grant).
	orgNoSub := uniqueOrgID(t)
	seedBillingNoSub(t, c, orgNoSub, "active", billingstate.ChargeDateFromTime(now.Add(-96*time.Hour)))

	// Active + Mollie sub but NULL next_charge_on. NULL means "no scheduled charge"
	// — a real state, e.g. a subscription whose schedule has not been read yet — and
	// must never read as "overdue since the epoch".
	orgNullSchedule := uniqueOrgID(t)
	seedBilling(t, c, orgNullSchedule, "pro", "active", 100000, billingstate.ChargeDate{})

	after, err := c.CountRenewalOverdue(ctx, now, renewalOverdueGraceTest)
	if err != nil {
		t.Fatalf("after overdue: %v", err)
	}
	if d := after - before; d != 1 {
		t.Errorf("overdue delta = %d, want 1 (only the active+sub+past-charge-date org)", d)
	}
}

// ---------- helpers ----------

// renewalOverdueGraceTest mirrors the worker's 36h grace so the test uses the same
// cutoff basis as production without importing the jobs package.
const renewalOverdueGraceTest = 36 * time.Hour

// scopedCount counts THIS org's invoice rows in the given odoo_sync_status, so a
// shared test DB's other rows don't perturb the assertion.
func scopedCount(t *testing.T, c *Client, orgID, status string) int {
	t.Helper()
	var n int
	err := c.getDB().QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM invoices WHERE org_id = $1 AND odoo_sync_status = $2`, orgID, status).Scan(&n)
	if err != nil {
		t.Fatalf("scoped count: %v", err)
	}
	return n
}

// mustInvoiceID resolves the invoices.id for an org's provider payment id.
func mustInvoiceID(t *testing.T, c *Client, orgID, providerPaymentID string) string {
	t.Helper()
	m, err := c.GetInvoiceMirrorByPaymentID(context.Background(), providerPaymentID)
	if err != nil {
		t.Fatalf("get invoice mirror by payment id: %v", err)
	}
	if m == nil {
		t.Fatalf("invoice mirror for %s not found", providerPaymentID)
	}
	return m.ID
}

// seedBillingNoSub inserts an active billing row with an EMPTY billing_subscription_id
// (a checkout that never activated a Mollie subscription), registering cleanup.
func seedBillingNoSub(t *testing.T, c *Client, orgID, status string, nextChargeOn billingstate.ChargeDate) {
	t.Helper()
	ctx := context.Background()
	_, err := c.getDB().ExecContext(ctx, `
		INSERT INTO organization_billing
			(organization_id, billing_customer_id, billing_subscription_id, plan_id, billing_interval,
			 pageview_limit, subscription_status, next_charge_on, created_at, updated_at)
		VALUES ($1, 'cst_nosub', '', 'pro', 'month', 100000, $2, $3, NOW(), NOW())`,
		orgID, status, nextChargeOn)
	if err != nil {
		t.Fatalf("seed billing (no sub): %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.getDB().ExecContext(ctx, `DELETE FROM organization_billing WHERE organization_id = $1`, orgID)
	})
}
