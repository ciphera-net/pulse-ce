-- Migrate existing trialing subscriptions to active (trial period removed)
UPDATE organization_billing SET subscription_status = 'active' WHERE subscription_status = 'trialing';
