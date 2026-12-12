-- 173_refund_intents.sql — what pulse KNOWS it asked Mollie to do.
--
-- 🔴 THE GAP THIS CLOSES. Before this, pulse issued a refund and forgot it.
-- Nothing durable recorded that money was in flight: `invoices` models charges
-- and credit notes, and a credit note is only written when Mollie SETTLES the
-- refund and calls the webhook back.
--
-- So `refundable_cents` — computed as charge − SUM(local credit notes) by both
-- the Refund button and the refund endpoint — read the FULL CHARGE for the
-- entire pending window. Measured on production 01-09-2026, ninety seconds
-- after the estate's first real Warden refund: Warden offered
-- `refundable_cents = 847` on a payment whose Mollie `amountRemaining` was
-- already `0.00`. Only Mollie stopped a second refund, and it did so as a 502
-- that reads like an outage rather than "you already refunded this".
--
-- This table is the missing in-between state. It is written the moment Mollie
-- accepts a refund, and cleared when the webhook books the credit note.
--
-- ⚠️ IT IS NOT AN ACCOUNTING RECORD and must never be treated as one. The
-- creditnota is the accounting record, it is still written only on settlement,
-- and nothing here reaches Odoo. This exists so the estate can answer "is money
-- already on its way out of this payment?" — a question `invoices` structurally
-- could not answer.
CREATE TABLE refund_intents (
    -- Mollie's refund id, e.g. re_RNvgmJ9GABKKztyJ6sCWJ. The primary key,
    -- because it is the only per-refund identity that exists — the same lesson
    -- that produced `refund_in_<refundID>` after the payment-keyed mirror
    -- silently dropped every refund after the first (28-08-2026).
    refund_id           TEXT PRIMARY KEY,
    -- ⚠️ A BARE UUID, NO FOREIGN KEY, and named `org_id` — matching `invoices`,
    -- which is the table this one shadows. Pulse has NO `organizations` table:
    -- an organization exists in Ciphera ID, and pulse holds only
    -- `organization_billing` / `organization_members`. `invoices` carries zero
    -- FK constraints for exactly this reason. A `REFERENCES organizations(id)`
    -- here would simply fail to apply.
    org_id              UUID NOT NULL,
    -- The charge this refund is drawn against. Matches
    -- invoices.source_payment_id on the credit note that eventually settles it.
    source_payment_id   TEXT NOT NULL,
    -- POSITIVE cents, unlike the credit-note mirror which stores negatives.
    -- This is "how much was asked for", not a ledger entry.
    amount_cents        BIGINT NOT NULL CHECK (amount_cents > 0),
    currency            TEXT NOT NULL DEFAULT 'EUR',
    reason              TEXT,
    -- The operator, when there was one. NULL for a refund pulse issued itself
    -- (a downgrade proration), which is a real and different case.
    actor_id            UUID,
    issued_at           TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- Set when the webhook books the credit note. NULL = still in flight, and
    -- that is exactly the set the refundable arithmetic subtracts.
    settled_at          TIMESTAMPTZ,
    -- Set when Mollie reports the refund failed. A failed refund moved no money
    -- and must stop being subtracted, or the payment looks permanently
    -- un-refundable.
    failed_at           TIMESTAMPTZ,
    CONSTRAINT ck_refund_intent_terminal_once
        CHECK (settled_at IS NULL OR failed_at IS NULL)
);

-- The hot read: "what is in flight against this payment right now".
CREATE INDEX idx_refund_intents_unsettled
    ON refund_intents (source_payment_id)
    WHERE settled_at IS NULL AND failed_at IS NULL;

-- For the staleness watch: an intent that never settles is a refund Mollie
-- accepted and never told us about again, which is a bookkeeping hole nothing
-- else in the estate can see.
CREATE INDEX idx_refund_intents_in_flight_age
    ON refund_intents (issued_at)
    WHERE settled_at IS NULL AND failed_at IS NULL;
