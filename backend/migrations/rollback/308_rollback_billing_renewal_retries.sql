-- Rollback of 308_billing_renewal_retries.sql: drops renewal_retries, renewal_retry_at, renewal_retry_payment_id and
-- renewal_retry_claimed_at. The code that reads and writes them (the billing pass's renewal tries, the payment webhook,
-- the reconciler, every statement that ends a failed payment) must be rolled back first or its statements will error. A
-- declined renewal is then left to Mollie and to the person updating the payment method again, as before the tries.
--
-- 🔴 REVERT THE BINARY ONLY WHILE NO TRY IS IN FLIGHT. A binary without the tries has no handler for a payment of type
-- renewal_retry: a try paid after the revert is answered as a paid payment that matched no handler
-- (unmatched_paid_payment), Mollie does not send it again, and the money is never booked nor the plan restored. A card
-- try settles within seconds, a direct debit try within days, and the billing pass makes new ones at its hourly run, so
-- check right after a run that this returns no row, then revert:
--
--   SELECT organization_id, renewal_retry_payment_id, renewal_retry_claimed_at
--     FROM organization_billing
--    WHERE renewal_retry_payment_id <> '' OR renewal_retry_claimed_at IS NOT NULL;
--
-- A row named there is a try Mollie holds or may hold: wait for its webhook, or settle it by hand at Mollie first.

SET LOCAL lock_timeout = '5s';

ALTER TABLE organization_billing
  DROP COLUMN IF EXISTS renewal_retry_claimed_at,
  DROP COLUMN IF EXISTS renewal_retry_payment_id,
  DROP COLUMN IF EXISTS renewal_retry_at,
  DROP COLUMN IF EXISTS renewal_retries;
