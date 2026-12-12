-- * Add billing columns to organizations (idempotent; no-op if organizations table does not exist).
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = 'organizations') THEN
        ALTER TABLE organizations ADD COLUMN IF NOT EXISTS pageview_limit BIGINT DEFAULT 1000;
        ALTER TABLE organizations ADD COLUMN IF NOT EXISTS billing_interval TEXT DEFAULT '';
        ALTER TABLE organizations ADD COLUMN IF NOT EXISTS current_period_end TIMESTAMPTZ;
        ALTER TABLE organizations ADD COLUMN IF NOT EXISTS stripe_customer_id TEXT DEFAULT '';
        ALTER TABLE organizations ADD COLUMN IF NOT EXISTS stripe_subscription_id TEXT DEFAULT '';
    END IF;
END $$;
