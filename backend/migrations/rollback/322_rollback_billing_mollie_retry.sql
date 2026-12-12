-- Rollback of 322_billing_mollie_retry.sql: drops mollie_retry_payment_id. The code that reads and writes it (POST
-- /api/billing/pay-now, the Billing page's read, the card-change checkout, the payment webhook, the reconciler, every
-- statement that ends a failed payment) must be rolled back first or its statements will error. Nothing is lost: the
-- column only records a payment Mollie holds, which Mollie's own list still names. Without it the Billing page no longer
-- says that a retry of Mollie's is being processed, and a Pay now still reads Mollie's list before it charges.

SET LOCAL lock_timeout = '5s';

ALTER TABLE organization_billing
  DROP COLUMN IF EXISTS mollie_retry_payment_id;
