-- Migration 108: Billing production hardening — idempotency, state machine, durable Odoo sync
--
-- Foundation A (atomicity/idempotency): a claim ledger keyed on
-- (payment_id, event_type) makes every Mollie webhook handler idempotent. Mollie
-- delivers at-least-once, so a duplicate delivery re-hits an already-claimed row
-- and no-ops; a handler that fails after claiming leaves a 'failed'/'processing'
-- row that a later redelivery may reclaim (see database.ClaimWebhookEvent for the
-- reclaim window). One row per logical event, not per HTTP POST.
--
-- Foundation B (state machine): organization_billing gains cancel_effective_at so
-- an at-period-end cancel records WHEN the downgrade lands (the lifecycle worker
-- applies free entitlements at that moment) instead of mutating entitlements at
-- request time. A CHECK pins subscription_status to the explicit state set;
-- '' stays "never subscribed" (full NULL-ification deferred — 39 scan sites).
--
-- Durable Odoo sync + VAT/OSS tracking: invoice-mirror rows now carry the sync
-- status/attempt bookkeeping the out-of-band sync worker retries against, plus
-- billing_country + vat_scenario so the OSS cross-border threshold can be summed.
-- Existing rows default to odoo_sync_status='synced' (they were synced under the
-- old inline path, or predate Odoo); new rows are inserted 'pending' explicitly.
--
-- Strictly additive; all guards are IF NOT EXISTS / IF EXISTS so re-apply is safe.

-- Webhook idempotency + claim ledger.
CREATE TABLE IF NOT EXISTS billing_webhook_events (
    payment_id   TEXT        NOT NULL,
    event_type   TEXT        NOT NULL,   -- first_payment | renewal | proration | mandate_update | failure | chargeback | refund_in
    org_id       UUID,
    status       TEXT        NOT NULL DEFAULT 'processing',  -- processing | done | failed
    attempts     INT         NOT NULL DEFAULT 1,
    last_error   TEXT        NOT NULL DEFAULT '',
    claimed_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    completed_at TIMESTAMPTZ,
    PRIMARY KEY (payment_id, event_type)
);

-- Subscription state machine support.
ALTER TABLE organization_billing
    ADD COLUMN IF NOT EXISTS cancel_effective_at TIMESTAMPTZ;

ALTER TABLE organization_billing
    DROP CONSTRAINT IF EXISTS organization_billing_status_check;
ALTER TABLE organization_billing
    ADD CONSTRAINT organization_billing_status_check
    CHECK (subscription_status IN ('', 'active', 'trialing', 'past_due', 'canceled'));

-- Durable Odoo sync + VAT/OSS tracking on the invoice mirror.
ALTER TABLE invoices
    ADD COLUMN IF NOT EXISTS billing_country       TEXT NOT NULL DEFAULT '';
ALTER TABLE invoices
    ADD COLUMN IF NOT EXISTS vat_scenario          TEXT NOT NULL DEFAULT '';
ALTER TABLE invoices
    ADD COLUMN IF NOT EXISTS odoo_sync_status      TEXT NOT NULL DEFAULT 'synced';  -- pending | synced | failed
ALTER TABLE invoices
    ADD COLUMN IF NOT EXISTS odoo_sync_attempts    INT  NOT NULL DEFAULT 0;
ALTER TABLE invoices
    ADD COLUMN IF NOT EXISTS odoo_sync_last_error  TEXT NOT NULL DEFAULT '';
ALTER TABLE invoices
    ADD COLUMN IF NOT EXISTS odoo_next_attempt_at  TIMESTAMPTZ;
ALTER TABLE invoices
    ADD COLUMN IF NOT EXISTS invoice_email_sent_at TIMESTAMPTZ;

-- Cheap due-work scan for the Odoo sync worker: only unsynced rows are candidates,
-- ordered by when they're next eligible.
CREATE INDEX IF NOT EXISTS idx_invoices_odoo_sync_pending
    ON invoices (odoo_next_attempt_at)
    WHERE odoo_sync_status IN ('pending', 'failed');
