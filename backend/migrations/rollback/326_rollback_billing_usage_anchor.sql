-- Rollback of 326_billing_usage_anchor.sql: drops usage_anchor_at. The code that reads and writes it (the payment
-- webhook's open amount, every statement that writes last_payment_at, the usage checker, the Billing read, Warden's
-- team usage) must be rolled back first or its statements will error. Without it the event meter counts from
-- last_payment_at again, so a team whose open amount was paid meters from that payment until its next renewal.

SET LOCAL lock_timeout = '5s';

ALTER TABLE organization_billing
  DROP COLUMN IF EXISTS usage_anchor_at;
