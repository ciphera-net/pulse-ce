//go:build !community

package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// billing_balance.go is the data layer for the Mollie balance-transaction mirror
// (migration 110). Mollie's org-level balance ledger — payments, fee deductions,
// settlement payouts, invoice compensations — is mirrored locally as immutable
// facts, then pushed to the MOL1 bank journal in Odoo out-of-band by the
// balance-sync worker. The mirror carries the same durable per-row sync
// bookkeeping (status/attempts/last_error/next_attempt_at) as the invoice mirror
// so a failed push retries with the shared backoff ladder. The worker walks each
// balance to exhaustion every pass and upserts ON CONFLICT DO NOTHING, so there
// is no watermark cursor — the immutable-fact dedup is the mirror's whole job.

// Balance-transaction Odoo sync statuses (mollie_balance_transactions.odoo_sync_status).
// These parallel billingstate's invoice Odoo statuses; 'skipped' is new to this
// path — a config-level problem (missing MOL1 journal) parks a row without
// counting it as a data failure, so it neither retries on the failure ladder nor
// alerts as a sync error.
const (
	balanceTxSynced  = "synced"
	balanceTxPending = "pending"
	balanceTxFailed  = "failed"
	balanceTxSkipped = "skipped"
)

// MollieBalanceTransaction is a local mirror row of one Mollie balance
// transaction. AmountCents is Mollie's resultAmount (net effect on the balance);
// InitialCents is the gross initialAmount, non-zero for payment-type rows whose
// fee is deducted in the same transaction. OdooNextAttemptAt is nullable (NULL
// once synced/skipped, or when no attempt is scheduled).
type MollieBalanceTransaction struct {
	ID                   string
	BalanceID            string
	Type                 string
	AmountCents          int
	InitialCents         int
	Currency             string
	ContextJSON          string
	TransactionAt        time.Time
	OdooSyncStatus       string
	OdooSyncAttempts     int
	OdooSyncLastError    string
	OdooNextAttemptAt    *time.Time
	OdooStatementLineIDs string
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

// mollieBalanceTxColumns is the canonical column list for MollieBalanceTransaction
// scans (columns in scanMollieBalanceTx order).
const mollieBalanceTxColumns = `id, balance_id, type, amount_cents, initial_cents, currency, context_json, transaction_at, odoo_sync_status, odoo_sync_attempts, odoo_sync_last_error, odoo_next_attempt_at, odoo_statement_line_ids, created_at, updated_at`

// scanMollieBalanceTx scans one mirror row (columns in mollieBalanceTxColumns order).
func scanMollieBalanceTx(scanFn func(...interface{}) error) (MollieBalanceTransaction, error) {
	var m MollieBalanceTransaction
	var nextAttemptAt sql.NullTime
	err := scanFn(
		&m.ID, &m.BalanceID, &m.Type, &m.AmountCents, &m.InitialCents, &m.Currency,
		&m.ContextJSON, &m.TransactionAt, &m.OdooSyncStatus, &m.OdooSyncAttempts,
		&m.OdooSyncLastError, &nextAttemptAt, &m.OdooStatementLineIDs,
		&m.CreatedAt, &m.UpdatedAt,
	)
	if err != nil {
		return m, err
	}
	if nextAttemptAt.Valid {
		m.OdooNextAttemptAt = &nextAttemptAt.Time
	}
	return m, nil
}

// UpsertMollieBalanceTransactions inserts a batch of mirror rows, skipping any id
// already present (ON CONFLICT (id) DO NOTHING). Balance transactions are
// immutable external facts, so there is no update path — a re-pull of the same id
// is a no-op. Returns the number of rows actually inserted so the worker can log
// how much new ledger it pulled. Empty currency defaults to EUR.
func (c *Client) UpsertMollieBalanceTransactions(ctx context.Context, txs []MollieBalanceTransaction) (int, error) {
	if len(txs) == 0 {
		return 0, nil
	}
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	// A freshly written 'pending' row is due for its first sync attempt immediately,
	// and NULL — not NOW() — is how that is expressed. ListBalanceTxDueOdooSync
	// already treats a NULL next-attempt as due (`IS NULL OR <= $1`) and orders it
	// first (NULLS FIRST), so NULL means "no retry schedule yet" under ANY clock.
	// Stamping NOW() wrote the DATABASE's clock into a column the worker compares
	// against its OWN process clock — see the same note on upsertInvoiceMirrorTx.
	// odoo_next_attempt_at is listed explicitly so the column DEFAULT NOW() from
	// migration 110 does NOT apply; an explicit NULL overrides it.
	const stmt = `
		INSERT INTO mollie_balance_transactions (
			id, balance_id, type, amount_cents, initial_cents, currency, context_json,
			transaction_at, odoo_sync_status, odoo_next_attempt_at, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'pending', NULL, NOW(), NOW())
		ON CONFLICT (id) DO NOTHING`

	var inserted int
	err := c.withTx(ctx, func(tx *sql.Tx) error {
		for _, t := range txs {
			currency := t.Currency
			if currency == "" {
				currency = "EUR"
			}
			res, err := tx.ExecContext(ctx, stmt,
				t.ID, t.BalanceID, t.Type, t.AmountCents, t.InitialCents, currency,
				t.ContextJSON, t.TransactionAt)
			if err != nil {
				return fmt.Errorf("upsert mollie balance transaction %s: %w", t.ID, err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return fmt.Errorf("upsert mollie balance transaction %s: rows affected: %w", t.ID, err)
			}
			inserted += int(n)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return inserted, nil
}

// ListBalanceTxDueOdooSync returns up to limit mirror rows whose Odoo sync is
// pending or failed and whose next-attempt time has arrived, oldest first.
// 'skipped' rows (config-parked) and 'synced' rows are excluded.
func (c *Client) ListBalanceTxDueOdooSync(ctx context.Context, now time.Time, limit int) ([]MollieBalanceTransaction, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	query := `
		SELECT ` + mollieBalanceTxColumns + `
		FROM mollie_balance_transactions
		WHERE odoo_sync_status IN ('pending', 'failed')
		  AND (odoo_next_attempt_at IS NULL OR odoo_next_attempt_at <= $1)
		ORDER BY odoo_next_attempt_at ASC NULLS FIRST, created_at ASC
		LIMIT $2`
	rows, err := c.getDB().QueryContext(ctx, query, now, limit)
	if err != nil {
		return nil, fmt.Errorf("list balance tx due odoo sync: %w", err)
	}
	defer rows.Close()

	var out []MollieBalanceTransaction
	for rows.Next() {
		m, err := scanMollieBalanceTx(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("scan mollie balance transaction: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// MarkBalanceTxSynced marks a mirror row as fully synced to Odoo, records the
// created statement-line id(s) (csv), and clears the retry bookkeeping.
func (c *Client) MarkBalanceTxSynced(ctx context.Context, id, lineIDs string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	const stmt = `
		UPDATE mollie_balance_transactions
		SET odoo_sync_status = 'synced',
		    odoo_sync_last_error = '',
		    odoo_statement_line_ids = $2,
		    odoo_next_attempt_at = NULL,
		    updated_at = NOW()
		WHERE id = $1`
	if _, err := c.getDB().ExecContext(ctx, stmt, id, lineIDs); err != nil {
		return fmt.Errorf("mark balance tx synced: %w", err)
	}
	return nil
}

// MarkBalanceTxFailed records a failed sync attempt: status failed, attempts++,
// error stored, and next-attempt scheduled with the shared exponential backoff off
// the new attempt count (same 1m/5m/25m/2h/12h-then-daily ladder as the invoice
// Odoo sync). Read-modify-write inside one tx so attempts++ and the backoff
// computed off it stay consistent (belt-and-braces; the worker already holds a
// distributed lock).
func (c *Client) MarkBalanceTxFailed(ctx context.Context, id, errMsg string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	return c.withTx(ctx, func(tx *sql.Tx) error {
		var attempts int
		err := tx.QueryRowContext(ctx,
			`SELECT odoo_sync_attempts FROM mollie_balance_transactions WHERE id = $1 FOR UPDATE`, id).Scan(&attempts)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("mark balance tx failed: transaction %s not found", id)
		}
		if err != nil {
			return fmt.Errorf("mark balance tx failed: read attempts: %w", err)
		}
		attempts++
		next := time.Now().Add(nextOdooAttemptDelay(attempts))
		const stmt = `
			UPDATE mollie_balance_transactions
			SET odoo_sync_status = 'failed',
			    odoo_sync_attempts = $2,
			    odoo_sync_last_error = $3,
			    odoo_next_attempt_at = $4,
			    updated_at = NOW()
			WHERE id = $1`
		if _, err := tx.ExecContext(ctx, stmt, id, attempts, errMsg, next); err != nil {
			return fmt.Errorf("mark balance tx failed: %w", err)
		}
		return nil
	})
}

// MarkBalanceTxSkipped parks a mirror row as skipped with a reason: a config-level
// problem (e.g. the MOL1 journal is missing) that is neither a data failure nor a
// success. Skipped rows drop out of the due-scan (so they neither retry on the
// failure ladder nor alert as sync errors) until the config is fixed and the row
// is re-queued out of band. attempts is NOT incremented — this is not a data
// failure. next_attempt_at is cleared.
func (c *Client) MarkBalanceTxSkipped(ctx context.Context, id, reason string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	const stmt = `
		UPDATE mollie_balance_transactions
		SET odoo_sync_status = 'skipped',
		    odoo_sync_last_error = $2,
		    odoo_next_attempt_at = NULL,
		    updated_at = NOW()
		WHERE id = $1`
	if _, err := c.getDB().ExecContext(ctx, stmt, id, reason); err != nil {
		return fmt.Errorf("mark balance tx skipped: %w", err)
	}
	return nil
}

// ---------- Observability aggregates (billing observability, design §2) ----------

// CountBalanceTxBySyncStatus returns the number of balance-transaction mirror rows
// whose Odoo sync is still outstanding, keyed by odoo_sync_status ('pending' or
// 'failed'). 'skipped' (config-parked) and 'synced' rows are excluded — they are
// not a live backlog. Both reported states are present with a zero count so a
// drained queue resets the gauge instead of holding a stale sample.
func (c *Client) CountBalanceTxBySyncStatus(ctx context.Context) (map[string]int, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	counts := map[string]int{"pending": 0, "failed": 0}
	const q = `
		SELECT odoo_sync_status, COUNT(*)
		FROM mollie_balance_transactions
		WHERE odoo_sync_status IN ('pending', 'failed')
		GROUP BY odoo_sync_status`
	rows, err := c.getDB().QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("count balance tx by sync status: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var status string
		var n int
		if err := rows.Scan(&status, &n); err != nil {
			return nil, fmt.Errorf("scan balance tx sync count: %w", err)
		}
		counts[status] = n
	}
	return counts, rows.Err()
}

// OldestPendingBalanceTxAge returns how long the oldest outstanding (pending or
// failed) balance-transaction mirror row has been waiting, measured from its
// created_at. Returns 0 when there is no backlog so the gauge reads 0 on an empty
// queue.
func (c *Client) OldestPendingBalanceTxAge(ctx context.Context) (time.Duration, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	const q = `
		SELECT EXTRACT(EPOCH FROM (NOW() - COALESCE(MIN(created_at), NOW())))
		FROM mollie_balance_transactions
		WHERE odoo_sync_status IN ('pending', 'failed')`
	var seconds float64
	if err := c.getDB().QueryRowContext(ctx, q).Scan(&seconds); err != nil {
		return 0, fmt.Errorf("oldest pending balance tx age: %w", err)
	}
	if seconds < 0 {
		seconds = 0
	}
	return time.Duration(seconds * float64(time.Second)), nil
}
