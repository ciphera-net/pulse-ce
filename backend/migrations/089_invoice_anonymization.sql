-- 089_invoice_anonymization.sql
-- B.1 Decision D2: when an organization is deleted, its invoice rows must
-- have PII columns NULLed but transactional fields preserved (Belgian VAT
-- requires 7-10y retention). Loosen NOT NULL on PII columns and add a
-- timestamp column to mark when anonymization happened.

ALTER TABLE invoices
    ALTER COLUMN billing_email DROP NOT NULL,
    ALTER COLUMN description   DROP NOT NULL;

ALTER TABLE invoices
    ADD COLUMN IF NOT EXISTS customer_anonymized_at TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS idx_invoices_anonymized_at
    ON invoices(customer_anonymized_at)
    WHERE customer_anonymized_at IS NOT NULL;
