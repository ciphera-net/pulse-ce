-- Rollback of 321_billing_pay_now.sql: drops open_amount_cents, open_amount_currency, pay_now_payment_id and
-- pay_now_started_at. The code that reads and writes them (POST /api/billing/pay-now, the Billing page's read, the
-- payment webhook, the reconciler, the billing pass, every statement that ends a failed payment) must be rolled back
-- first or its statements will error. A past-due team then pays its open amount through "Update payment method" only,
-- as before.
--
-- 🔴 REVERT THE BINARY ONLY WHILE NO PAY NOW IS IN FLIGHT. A Pay now is typed as the dunning cure, which a binary
-- without it still books (handleDunningCure), so money is never lost; but a binary without the Pay now columns no
-- longer holds the card change, the renewal tries and a second Pay now back while one is at Mollie (a direct debit
-- takes days), so the open amount could then be asked for twice. Check that this returns no row, then revert:
--
--   SELECT organization_id, pay_now_payment_id, pay_now_started_at
--     FROM organization_billing
--    WHERE pay_now_payment_id <> '' OR pay_now_started_at IS NOT NULL;
--
-- A row named there is a Pay now Mollie holds or may hold: wait for its webhook, or settle it by hand at Mollie first.

SET LOCAL lock_timeout = '5s';

ALTER TABLE organization_billing
  DROP COLUMN IF EXISTS pay_now_started_at,
  DROP COLUMN IF EXISTS pay_now_payment_id,
  DROP COLUMN IF EXISTS open_amount_currency,
  DROP COLUMN IF EXISTS open_amount_cents;
