ALTER TABLE organization_billing ADD COLUMN IF NOT EXISTS billing_address TEXT NOT NULL DEFAULT '';
ALTER TABLE organization_billing ADD COLUMN IF NOT EXISTS billing_city TEXT NOT NULL DEFAULT '';
ALTER TABLE organization_billing ADD COLUMN IF NOT EXISTS billing_postal_code TEXT NOT NULL DEFAULT '';
