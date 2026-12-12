-- Rollback for 160 — drops the orphan-subscription record. The handler code
-- that reads/writes it must be rolled back first.

ALTER TABLE billing_webhook_events
  DROP COLUMN IF EXISTS created_subscription_id;

DELETE FROM schema_migrations WHERE filename = '160_webhook_created_subscription.sql';
