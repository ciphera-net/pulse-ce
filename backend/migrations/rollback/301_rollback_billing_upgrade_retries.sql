-- Rollback of 301_billing_upgrade_retries.sql: drops upgrade_retries, upgrade_retry_at and upgrade_payment_id. The code
-- that reads and writes them (the billing pass's upgrade retries, the payment webhook, the plan change, every statement
-- that clears a pending plan change) must be rolled back first or its statements will error. A failed upgrade charge is
-- then dropped at once again, as before the retries.

SET LOCAL lock_timeout = '5s';

ALTER TABLE organization_billing
  DROP COLUMN IF EXISTS upgrade_payment_id,
  DROP COLUMN IF EXISTS upgrade_retry_at,
  DROP COLUMN IF EXISTS upgrade_retries;
