-- 321_billing_pay_now.sql: "Pay now" for a past-due team's open amount (09-12-2026, ruling R164).
--
-- A past-due team's owner pays the open amount in one click (POST /api/billing/pay-now): a one-off recurring payment on
-- the team's saved payment method while Mollie states it valid, typed as the dunning cure, so a paid one restores the
-- plan through the cure's code; with no valid saved method, Mollie's checkout for the open amount opens instead (the
-- card change's). These columns sit on the team's billing row beside payment_failed_at, the failure they belong to. The
-- Billing page reads them without asking Mollie, and they keep one payment of the open amount at a time:
--
--   open_amount_cents     what the failed renewal tried to take, VAT included. The payment webhook sets it from the
--                         failed renewal's own amount when it records the failure; for a team already past due when
--                         this ships, the reconciler's hourly read fills it from the amount the team's Mollie
--                         subscription states (billing.OpenAmount, the amount the tries and the card change charge),
--                         and a Pay now corrects it to that amount should the two ever differ. NULL when not known.
--   open_amount_currency  its currency; '' when not known.
--   pay_now_payment_id    the Mollie payment of the team's Pay now while it may still be paid (a card answers within
--                         seconds, a direct debit within days); '' when none. The payment webhook clears it when the
--                         payment fails, expires or is canceled; a paid one ends the failure, which clears it.
--   pay_now_started_at    when that Pay now was claimed: set under the team's billing lock BEFORE Mollie is asked to
--                         create the payment, so a second click, the billing pass and the card change see it at once.
--                         A claim with no payment named (Mollie answered the create unclearly) holds for an hour
--                         (billing.PayNowClaimLease); after it, Mollie's own list of the team's payments decides.
--                         NULL when none.
--
-- Every statement that ends the failure resets all four with the renewal tries in the same statement
-- (database.renewalRetryResetSet: the clearing of payment_failed_at, the moves to the free plan, the cancellations).
-- Defaulted or NULL, so existing rows need nothing. No index: the billing pass's hourly read of the Pay now payments to
-- read back scans a small table.
--
-- LOCK: ADD COLUMN with a constant default, or none, is a catalog change (no rewrite since Postgres 11) under ACCESS
-- EXCLUSIVE on a small table, bounded below.
--
-- ROLLBACK: rollback/321_rollback_billing_pay_now.sql (the binary reverted first, and only with no Pay now in flight:
-- see its header).

SET LOCAL lock_timeout = '5s';

ALTER TABLE organization_billing
  ADD COLUMN IF NOT EXISTS open_amount_cents BIGINT,
  ADD COLUMN IF NOT EXISTS open_amount_currency TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS pay_now_payment_id TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS pay_now_started_at TIMESTAMPTZ;
