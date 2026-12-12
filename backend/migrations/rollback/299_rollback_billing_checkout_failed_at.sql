-- Rollback of 299_billing_checkout_failed_at.sql: drops checkout_failed_at. The code that reads and writes it (the
-- payment webhook, the checkout marker, the subscription answer) must be rolled back first or its statements will error.

SET LOCAL lock_timeout = '5s';

ALTER TABLE organization_billing
  DROP COLUMN IF EXISTS checkout_failed_at;
