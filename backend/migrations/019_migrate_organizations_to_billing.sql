-- * Part 2: Migrate data from organizations and drop it (only when upgrading from pre-018).
-- * On fresh installs the organizations table does not exist; this block is a no-op.
DO $$
BEGIN
  IF EXISTS (
    SELECT 1 FROM information_schema.tables
    WHERE table_schema = 'public' AND table_name = 'organizations'
  ) THEN
    INSERT INTO organization_billing (
      organization_id, stripe_customer_id, stripe_subscription_id, plan_id,
      billing_interval, pageview_limit, subscription_status, current_period_end, created_at, updated_at
    )
    SELECT
      id,
      COALESCE(stripe_customer_id, ''),
      COALESCE(stripe_subscription_id, ''),
      COALESCE(plan_id, 'free'),
      COALESCE(billing_interval, ''),
      COALESCE(pageview_limit, 1000),
      COALESCE(subscription_status, ''),
      current_period_end,
      COALESCE(created_at, NOW()),
      COALESCE(updated_at, NOW())
    FROM organizations
    ON CONFLICT (organization_id) DO NOTHING;

    DROP TABLE organizations CASCADE;
  END IF;
END $$;
