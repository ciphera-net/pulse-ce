-- * Add last_payment_at to organization_billing (updated on invoice.payment_succeeded webhook).
ALTER TABLE organization_billing ADD COLUMN IF NOT EXISTS last_payment_at TIMESTAMPTZ;
