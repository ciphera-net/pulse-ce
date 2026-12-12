-- * Add business_name to organization_billing (from Stripe Checkout custom field).
ALTER TABLE organization_billing ADD COLUMN IF NOT EXISTS business_name TEXT DEFAULT '';
