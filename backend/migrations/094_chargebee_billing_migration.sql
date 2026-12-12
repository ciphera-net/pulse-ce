-- 094_chargebee_billing_migration.sql
-- Mollie → Chargebee migration. Pre-launch, zero active subscribers.

-- 1. Rename Mollie-specific column to generic name
ALTER TABLE organization_billing
  RENAME COLUMN mollie_mandate_id TO payment_source_id;

-- 2. Update index (old Stripe-era index name may still exist)
DROP INDEX IF EXISTS idx_organization_billing_stripe_customer_id;
CREATE INDEX IF NOT EXISTS idx_organization_billing_customer_id
  ON organization_billing(billing_customer_id) WHERE billing_customer_id != '';

-- 3. Slim down invoices table
ALTER TABLE invoices
  RENAME COLUMN mollie_payment_id TO provider_payment_id;

ALTER TABLE invoices
  DROP COLUMN IF EXISTS pdf_data,
  DROP COLUMN IF EXISTS retry_count,
  DROP COLUMN IF EXISTS last_error,
  DROP COLUMN IF EXISTS odoo_invoice_id;

-- 4. Clean old invoices first (pre-launch, no real transactions)
TRUNCATE invoices;

-- 5. Simplify invoice status constraint (safe now that table is empty)
ALTER TABLE invoices
  DROP CONSTRAINT IF EXISTS invoices_status_check;

ALTER TABLE invoices
  ADD CONSTRAINT invoices_status_check
  CHECK (status IN ('paid', 'failed', 'refunded', 'voided'));

-- 6. Reset all billing state (pre-launch, no real subscribers)
UPDATE organization_billing SET
  billing_customer_id = '',
  billing_subscription_id = '',
  payment_source_id = NULL,
  subscription_status = '',
  cancel_at_period_end = FALSE,
  current_period_end = NULL,
  last_payment_at = NULL
WHERE plan_id != 'free';
