ALTER TABLE organization_billing
ADD COLUMN IF NOT EXISTS billing_mandate_id TEXT DEFAULT '';
