//go:build !community

package database

import (
	"context"
	"testing"
	"time"
)

// DB-backed tests for the Mollie balance-transaction mirror (migration 110).
// Gated on TEST_DATABASE_URL via billingTxTestDB (see billing_tx_test.go);
// self-skips when unset. Covers upsert idempotency, the due-scan + backoff ladder,
// and the cursor query.

// seedBalanceTxCleanup registers deletion of a batch of mirror rows by id.
func seedBalanceTxCleanup(t *testing.T, c *Client, ids ...string) {
	t.Helper()
	t.Cleanup(func() {
		ctx := context.Background()
		for _, id := range ids {
			_, _ = c.getDB().ExecContext(ctx, `DELETE FROM mollie_balance_transactions WHERE id = $1`, id)
		}
	})
}

// mustGetBalanceTx reads a single mirror row by id, failing if absent.
func mustGetBalanceTx(t *testing.T, c *Client, id string) MollieBalanceTransaction {
	t.Helper()
	m, err := scanMollieBalanceTx(func(args ...interface{}) error {
		return c.getDB().QueryRowContext(context.Background(),
			`SELECT `+mollieBalanceTxColumns+` FROM mollie_balance_transactions WHERE id = $1`, id,
		).Scan(args...)
	})
	if err != nil {
		t.Fatalf("get balance tx %s: %v", id, err)
	}
	return m
}

// ---------- Upsert idempotency ----------

func TestBalanceTxUpsertIdempotency(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	balanceID := "bal_idem_" + uniqueTail()
	id1 := "baltr_a_" + uniqueTail()
	id2 := "baltr_b_" + uniqueTail()
	seedBalanceTxCleanup(t, c, id1, id2)

	at := time.Now().UTC().Truncate(time.Second)
	batch := []MollieBalanceTransaction{
		{ID: id1, BalanceID: balanceID, Type: "payment", AmountCents: 1500, InitialCents: 1815, Currency: "EUR", ContextJSON: `{"paymentId":"tr_x"}`, TransactionAt: at},
		{ID: id2, BalanceID: balanceID, Type: "outgoing-transfer", AmountCents: -1500, Currency: "", ContextJSON: "", TransactionAt: at.Add(time.Minute)},
	}

	// First pull inserts both.
	inserted, err := c.UpsertMollieBalanceTransactions(ctx, batch)
	if err != nil {
		t.Fatalf("first upsert: %v", err)
	}
	if inserted != 2 {
		t.Errorf("first upsert inserted = %d, want 2", inserted)
	}

	// Re-pull of the same batch is a no-op (immutable facts, DO NOTHING).
	inserted2, err := c.UpsertMollieBalanceTransactions(ctx, batch)
	if err != nil {
		t.Fatalf("second upsert: %v", err)
	}
	if inserted2 != 0 {
		t.Errorf("re-pull inserted = %d, want 0 (idempotent)", inserted2)
	}

	// Mixed batch: one known + one new → only the new one counts.
	id3 := "baltr_c_" + uniqueTail()
	seedBalanceTxCleanup(t, c, id3)
	mixed := []MollieBalanceTransaction{
		batch[0],
		{ID: id3, BalanceID: balanceID, Type: "movement", AmountCents: 42, Currency: "EUR", TransactionAt: at.Add(2 * time.Minute)},
	}
	inserted3, err := c.UpsertMollieBalanceTransactions(ctx, mixed)
	if err != nil {
		t.Fatalf("mixed upsert: %v", err)
	}
	if inserted3 != 1 {
		t.Errorf("mixed upsert inserted = %d, want 1", inserted3)
	}

	// Field round-trip + defaults: empty currency → EUR, new rows start pending
	// and immediately due — which is a NULL next_attempt_at, not a NOW() stamp.
	got := mustGetBalanceTx(t, c, id1)
	if got.Type != "payment" || got.AmountCents != 1500 || got.InitialCents != 1815 {
		t.Errorf("row1 = %+v, want type=payment amount=1500 initial=1815", got)
	}
	if got.ContextJSON != `{"paymentId":"tr_x"}` {
		t.Errorf("row1 context_json = %q, want the raw context", got.ContextJSON)
	}
	if got.OdooSyncStatus != balanceTxPending {
		t.Errorf("row1 sync status = %q, want pending", got.OdooSyncStatus)
	}
	// Pins the clock-domain invariant: a fresh pending row carries NO retry
	// schedule. Writing NOW() here would stamp the DATABASE's clock into a column
	// the worker compares against its OWN process clock, so the row would drop out
	// of the due list whenever the postgres pod's clock ran ahead of the worker's.
	if got.OdooNextAttemptAt != nil {
		t.Errorf("row1 next_attempt_at = %v, want nil (NULL = due immediately, clock-independent)", got.OdooNextAttemptAt)
	}
	got2 := mustGetBalanceTx(t, c, id2)
	if got2.Currency != "EUR" {
		t.Errorf("row2 currency = %q, want EUR (empty defaulted)", got2.Currency)
	}
	if got2.InitialCents != 0 {
		t.Errorf("row2 initial_cents = %d, want 0 (default)", got2.InitialCents)
	}

	// Empty batch is a trivial no-op.
	if n, err := c.UpsertMollieBalanceTransactions(ctx, nil); err != nil || n != 0 {
		t.Errorf("empty upsert = (%d, %v), want (0, nil)", n, err)
	}
}

// ---------- Due-scan ordering + backoff ladder + status transitions ----------

func TestBalanceTxDueScanAndBackoff(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	balanceID := "bal_due_" + uniqueTail()
	pending := "baltr_pending_" + uniqueTail()
	synced := "baltr_synced_" + uniqueTail()
	skipped := "baltr_skipped_" + uniqueTail()
	seedBalanceTxCleanup(t, c, pending, synced, skipped)

	base := time.Now().UTC().Truncate(time.Second)
	if _, err := c.UpsertMollieBalanceTransactions(ctx, []MollieBalanceTransaction{
		{ID: pending, BalanceID: balanceID, Type: "payment", AmountCents: 100, Currency: "EUR", TransactionAt: base},
		{ID: synced, BalanceID: balanceID, Type: "payment", AmountCents: 200, Currency: "EUR", TransactionAt: base.Add(time.Minute)},
		{ID: skipped, BalanceID: balanceID, Type: "movement", AmountCents: 5, Currency: "EUR", TransactionAt: base.Add(2 * time.Minute)},
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// Move one to synced, one to skipped — neither should appear in the due list.
	if err := c.MarkBalanceTxSynced(ctx, synced, "1551,1552"); err != nil {
		t.Fatalf("mark synced: %v", err)
	}
	if err := c.MarkBalanceTxSkipped(ctx, skipped, "MOL1 journal missing"); err != nil {
		t.Fatalf("mark skipped: %v", err)
	}

	due, err := c.ListBalanceTxDueOdooSync(ctx, time.Now(), 50)
	if err != nil {
		t.Fatalf("due scan: %v", err)
	}
	if !balanceTxInList(due, pending) {
		t.Errorf("due list %v missing pending %s", balanceTxIDs(due), pending)
	}
	if balanceTxInList(due, synced) {
		t.Errorf("due list wrongly includes synced %s", synced)
	}
	if balanceTxInList(due, skipped) {
		t.Errorf("due list wrongly includes skipped %s", skipped)
	}

	// Synced row: line ids recorded, retry bookkeeping cleared.
	syncedRow := mustGetBalanceTx(t, c, synced)
	if syncedRow.OdooSyncStatus != balanceTxSynced {
		t.Errorf("synced status = %q, want synced", syncedRow.OdooSyncStatus)
	}
	if syncedRow.OdooStatementLineIDs != "1551,1552" {
		t.Errorf("synced line ids = %q, want '1551,1552'", syncedRow.OdooStatementLineIDs)
	}
	if syncedRow.OdooNextAttemptAt != nil {
		t.Errorf("synced next_attempt_at = %v, want nil", syncedRow.OdooNextAttemptAt)
	}

	// Skipped row: reason stored, attempts NOT incremented, next_attempt cleared.
	skippedRow := mustGetBalanceTx(t, c, skipped)
	if skippedRow.OdooSyncStatus != balanceTxSkipped {
		t.Errorf("skipped status = %q, want skipped", skippedRow.OdooSyncStatus)
	}
	if skippedRow.OdooSyncAttempts != 0 {
		t.Errorf("skipped attempts = %d, want 0 (config problem, not data failure)", skippedRow.OdooSyncAttempts)
	}
	if skippedRow.OdooSyncLastError != "MOL1 journal missing" {
		t.Errorf("skipped last_error = %q", skippedRow.OdooSyncLastError)
	}

	// Fail the pending row: status failed, attempts=1, next scheduled ~1m out (first
	// ladder step), and it drops out of the immediately-due window.
	if err := c.MarkBalanceTxFailed(ctx, pending, "odoo 500"); err != nil {
		t.Fatalf("mark failed: %v", err)
	}
	failed := mustGetBalanceTx(t, c, pending)
	if failed.OdooSyncStatus != balanceTxFailed {
		t.Errorf("failed status = %q, want failed", failed.OdooSyncStatus)
	}
	if failed.OdooSyncAttempts != 1 {
		t.Errorf("failed attempts = %d, want 1", failed.OdooSyncAttempts)
	}
	if failed.OdooSyncLastError != "odoo 500" {
		t.Errorf("failed last_error = %q, want 'odoo 500'", failed.OdooSyncLastError)
	}
	if failed.OdooNextAttemptAt == nil || !failed.OdooNextAttemptAt.After(time.Now()) {
		t.Errorf("failed next_attempt_at = %v, want a future time", failed.OdooNextAttemptAt)
	}
	// First-step backoff is 1m; the scheduled time must sit within a sane window.
	if got := failed.OdooNextAttemptAt.Sub(base); got > 3*time.Minute {
		t.Errorf("first-attempt backoff scheduled %v out, want ~1m (ladder head)", got)
	}

	// Backoff pushes the failed row out of the immediately-due set.
	dueNow, err := c.ListBalanceTxDueOdooSync(ctx, time.Now(), 50)
	if err != nil {
		t.Fatalf("re-scan due: %v", err)
	}
	if balanceTxInList(dueNow, pending) {
		t.Error("failed row still due before its backoff elapses")
	}
	// But it IS due again once its next_attempt_at has passed.
	dueLater, err := c.ListBalanceTxDueOdooSync(ctx, failed.OdooNextAttemptAt.Add(time.Second), 50)
	if err != nil {
		t.Fatalf("scan due later: %v", err)
	}
	if !balanceTxInList(dueLater, pending) {
		t.Error("failed row not due again after its backoff window")
	}

	// Second failure: attempts=2 and the backoff grows (ladder second step = 5m).
	if err := c.MarkBalanceTxFailed(ctx, pending, "odoo 502"); err != nil {
		t.Fatalf("second mark failed: %v", err)
	}
	failed2 := mustGetBalanceTx(t, c, pending)
	if failed2.OdooSyncAttempts != 2 {
		t.Errorf("second failure attempts = %d, want 2", failed2.OdooSyncAttempts)
	}
	if !failed2.OdooNextAttemptAt.After(*failed.OdooNextAttemptAt) {
		t.Errorf("second backoff %v not after first %v", failed2.OdooNextAttemptAt, failed.OdooNextAttemptAt)
	}

	// A subsequent success clears the failure bookkeeping.
	if err := c.MarkBalanceTxSynced(ctx, pending, "1600"); err != nil {
		t.Fatalf("mark synced after fail: %v", err)
	}
	recovered := mustGetBalanceTx(t, c, pending)
	if recovered.OdooSyncStatus != balanceTxSynced || recovered.OdooSyncLastError != "" || recovered.OdooNextAttemptAt != nil {
		t.Errorf("recovered = %+v, want synced + cleared error + nil next_attempt", recovered)
	}
}

// MarkBalanceTxFailed on a missing id must error rather than silently no-op.
func TestBalanceTxFailedMissingRow(t *testing.T) {
	c := billingTxTestDB(t)
	ctx := context.Background()
	if err := c.MarkBalanceTxFailed(ctx, "baltr_nonexistent_"+uniqueTail(), "boom"); err == nil {
		t.Error("MarkBalanceTxFailed on a missing row = nil, want an error")
	}
}

// ---------- helpers ----------

func balanceTxInList(ms []MollieBalanceTransaction, id string) bool {
	for _, m := range ms {
		if m.ID == id {
			return true
		}
	}
	return false
}

func balanceTxIDs(ms []MollieBalanceTransaction) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.ID
	}
	return out
}

// uniqueTail returns a short unique suffix so parallel/repeated runs don't collide
// on the TEXT primary key or balance ids.
var balCounter int

func uniqueTail() string {
	balCounter++
	return time.Now().Format("150405.000000") + "_" + itoaPad(balCounter)
}

func itoaPad(n int) string {
	const digits = "0123456789"
	if n == 0 {
		return "0"
	}
	var buf [12]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = digits[n%10]
		n /= 10
	}
	return string(buf[i:])
}
