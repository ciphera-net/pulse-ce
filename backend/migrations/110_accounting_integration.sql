-- Migration 110: Accounting integration — Mollie balance-transaction mirror + invoice service periods
--
-- Gap 1+2 (Mollie→Odoo money flow): a local mirror of Mollie's org-level balance
-- ledger. Mollie balance transactions (payments, fee deductions, settlement
-- payouts, invoice compensations) are immutable external facts; we land them here
-- first, then push each to the MOL1 bank journal in Odoo out-of-band. Mirroring
-- before pushing means retries, observability, and E2E assertions never depend on
-- re-querying Mollie. The same durable per-row sync bookkeeping as the invoice
-- mirror (status/attempts/last_error/next_attempt_at + partial index) drives the
-- backoff-retrying sync worker; the mirror itself doubles as the pagination cursor
-- (newest already-mirrored id per balance), so there is no separate state table.
--
-- Gap 4 (deferred revenue): the invoice mirror gains a nullable service period.
-- Yearly-subscription deferred revenue is legally required (RD art. 33 + CBN
-- 2012/17, account 493) but invoices carried no service period anywhere. NULL
-- means "period unknown" (all pre-110 rows, refunds); the deferral feature only
-- acts on rows that carry BOTH dates. No backfill — historical rows keep NULL
-- (repo nullable-over-sentinel rule).
--
-- Strictly additive; every guard is IF NOT EXISTS so re-apply is safe.

-- Local mirror of Mollie balance transactions (org-level ledger).
CREATE TABLE IF NOT EXISTS mollie_balance_transactions (
    id                   TEXT PRIMARY KEY,               -- baltr_...
    balance_id           TEXT NOT NULL,                  -- bal_...
    type                 TEXT NOT NULL,                  -- payment | outgoing-transfer | movement | invoice-compensation | ...
    amount_cents         INT  NOT NULL,                  -- resultAmount (net effect on balance)
    initial_cents        INT  NOT NULL DEFAULT 0,        -- initialAmount (gross, for payment-type splits)
    currency             TEXT NOT NULL DEFAULT 'EUR',
    context_json         TEXT NOT NULL DEFAULT '',       -- raw context object (paymentId etc.)
    transaction_at       TIMESTAMPTZ NOT NULL,           -- Mollie createdAt
    odoo_sync_status     TEXT NOT NULL DEFAULT 'pending',  -- pending | synced | failed | skipped
    odoo_sync_attempts   INT  NOT NULL DEFAULT 0,
    odoo_sync_last_error TEXT NOT NULL DEFAULT '',
    odoo_next_attempt_at TIMESTAMPTZ DEFAULT NOW(),
    odoo_statement_line_ids TEXT NOT NULL DEFAULT '',    -- csv of created line ids (1 or 2)
    created_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Cheap due-work scan for the balance-sync worker: only unsynced rows are
-- candidates, ordered by when they're next eligible.
CREATE INDEX IF NOT EXISTS idx_mollie_baltr_sync_pending
    ON mollie_balance_transactions (odoo_next_attempt_at)
    WHERE odoo_sync_status IN ('pending', 'failed');

-- Service period on the invoice mirror (deferred revenue + audit trail). Nullable:
-- NULL = period unknown (all pre-110 rows, refunds). No backfill.
ALTER TABLE invoices ADD COLUMN IF NOT EXISTS period_start TIMESTAMPTZ;
ALTER TABLE invoices ADD COLUMN IF NOT EXISTS period_end   TIMESTAMPTZ;
