-- * Add columns for Mollie billing migration (from Polar)
ALTER TABLE organization_billing
  ADD COLUMN IF NOT EXISTS mollie_mandate_id TEXT,
  ADD COLUMN IF NOT EXISTS cancel_at_period_end BOOLEAN DEFAULT FALSE,
  ADD COLUMN IF NOT EXISTS billing_country TEXT,
  ADD COLUMN IF NOT EXISTS vat_id TEXT;
