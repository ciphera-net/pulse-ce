-- 322_billing_mollie_retry.sql: Mollie's own retry of a past-due team's failed renewal, while it is in progress
-- (09-12-2026).
--
-- While a team's subscription is live after a failed renewal, Mollie retries the charge itself: each retry is a new
-- payment of that subscription, and a direct debit takes days to settle. "Pay now" (POST /api/billing/pay-now) never
-- charges the open amount while Mollie holds such a payment; it answers that a payment is already being processed. The
-- Billing page reads the billing row only, never Mollie, so the row records the payment Pulse found:
--
--   mollie_retry_payment_id  the payment of the team's subscription that Mollie holds for its failed renewal, open,
--                            pending or authorized, or paid and not booked yet; '' when none. Set by Pay now when it
--                            finds one, and kept true by the reconciler's hourly read of every past-due team's
--                            payments (set to the one Mollie holds, cleared when it holds none). Cleared by the
--                            payment webhook when that payment fails, expires or is canceled
--                            (database.ApplyPaymentFailure, database.EndMollieRetryPayment); a paid one ends the
--                            failure, which resets it with the open amount (database.payNowResetSet).
--
-- While it is set, the Billing read says a payment is being processed and offers no Pay now, and the card-change
-- checkout asks for no amount, so the open amount is never asked for twice.
--
-- Defaulted, so existing rows need nothing. No index: nothing lists rows by it.
--
-- LOCK: ADD COLUMN with a constant default is a catalog change (no rewrite since Postgres 11) under ACCESS EXCLUSIVE on
-- a small table, bounded below.
--
-- ROLLBACK: rollback/322_rollback_billing_mollie_retry.sql (the binary reverted first).

SET LOCAL lock_timeout = '5s';

ALTER TABLE organization_billing
  ADD COLUMN IF NOT EXISTS mollie_retry_payment_id TEXT NOT NULL DEFAULT '';
