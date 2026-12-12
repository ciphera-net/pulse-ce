ALTER TABLE organization_billing ADD COLUMN IF NOT EXISTS payment_failed_at TIMESTAMPTZ;
