-- 257_payment_method_update_attempt.sql: the payment method update a team started last, kept so the Billing page can
-- ask what became of it when Mollie sends the person back (settings follow-ups, plan
-- an internal note §6; copy deck §10.8.8). Mollie sends every outcome but an
-- explicit cancel to the same return address, so the page said "Payment method updated" after a failed payment too.
--
--   payment_method_update_payment_id  the Mollie payment of the latest "Update payment method" checkout
--                                     (UpdatePaymentMethodHandler: a €0 check, or a past-due team's open amount),
--                                     replaced by the next one. Never empty.
--   payment_method_update_started_at  when that checkout was created. Set together with the payment, or neither.
--
-- GET /api/billing/payment-method-update reads them: the webhook's claim of that payment (mandate_update or
-- dunning_cure, done) means the new method is stored; otherwise Mollie's status of the payment says whether it is
-- still open or failed. Neither column is billing state: nothing else reads them.
--
-- LOCK: two nullable ADD COLUMNs are catalogue changes; the CHECKs validate the existing rows, every one NULL in both,
-- under a brief ACCESS EXCLUSIVE lock on organization_billing (4 rows in production on 06-11-2026, migration 252).
-- IDEMPOTENT: IF NOT EXISTS on both columns, and the pair CHECK is added once.
--
-- ROLLBACK: rollback/257_rollback_payment_method_update_attempt.sql (the binary reverted first).

SET LOCAL lock_timeout = '5s';

ALTER TABLE organization_billing ADD COLUMN IF NOT EXISTS payment_method_update_payment_id TEXT
    CHECK (payment_method_update_payment_id <> '');
ALTER TABLE organization_billing ADD COLUMN IF NOT EXISTS payment_method_update_started_at TIMESTAMPTZ;

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint
                    WHERE conname = 'ck_organization_billing_payment_method_update_pair'
                      AND conrelid = 'organization_billing'::regclass) THEN
        ALTER TABLE organization_billing ADD CONSTRAINT ck_organization_billing_payment_method_update_pair
            CHECK ((payment_method_update_payment_id IS NULL) = (payment_method_update_started_at IS NULL));
    END IF;
END
$$;
