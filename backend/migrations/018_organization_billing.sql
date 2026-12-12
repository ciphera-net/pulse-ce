-- * Replace organizations with organization_billing (Pulse keeps only billing data; org identity lives in ciphera-id).
-- * Part 1: Create the new table and index. Run this first.

CREATE TABLE IF NOT EXISTS organization_billing (
    organization_id UUID PRIMARY KEY,
    stripe_customer_id TEXT DEFAULT '',
    stripe_subscription_id TEXT DEFAULT '',
    plan_id TEXT DEFAULT 'free',
    billing_interval TEXT DEFAULT '',
    pageview_limit BIGINT DEFAULT 1000,
    subscription_status TEXT DEFAULT '',
    current_period_end TIMESTAMPTZ,
    created_at TIMESTAMPTZ DEFAULT NOW(),
    updated_at TIMESTAMPTZ DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_organization_billing_stripe_customer_id ON organization_billing(stripe_customer_id) WHERE stripe_customer_id != '';
