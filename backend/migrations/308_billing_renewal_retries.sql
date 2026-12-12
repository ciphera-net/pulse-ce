-- 308_billing_renewal_retries.sql: Pulse's own tries of a failed renewal (08-12-2026).
--
-- Mollie ends a card subscription at its first declined renewal, in the same second, and revokes the subscription's
-- fixed mandate with it; the payment-failed window then ran to day 14 with no try at all, while the email said the
-- charge would be tried again. Once Mollie has ended the subscription of a team whose renewal failed, Pulse now tries
-- the open amount itself: up to five times, once a day from the failure, from the billing pass
-- (internal/jobs/billing_renewal_retry.go), and only on the mandate the declined renewal was charged on, while it is
-- valid. While Mollie's subscription is live (it retries a SEPA renewal itself), Pulse charges nothing. These columns
-- are the tries' state, on the team's billing row beside payment_failed_at, the failure they belong to:
--
--   renewal_retries           how many of the five tries the failure has used (0 to 5): the tries made, and for a team
--                             that joined a day or more after the failure, the days already passed.
--   renewal_retry_at          when the billing pass next acts: the next try's due time; while a claim is open, the end
--                             of that claim's lease; while a try is with Mollie, when the pass reads it back there if its
--                             webhook has not settled it (the lease, then an hour later each time Mollie still holds it
--                             open), so a webhook Mollie never delivered does not hold the tries until day 14. NULL
--                             before the team joins and once its tries are over.
--   renewal_retry_payment_id  the Mollie payment of the try in flight, once Mollie has named it; '' when none is known.
--   renewal_retry_claimed_at  when the billing pass claimed the try it has not named a payment for yet (a pass that
--                             stopped between the claim and the record, or a create Mollie answered unclearly, so the
--                             try may exist at Mollie); NULL otherwise. It tells a claim's lease from a due time in
--                             renewal_retry_at, so nothing else asks for the open amount while such a try may be paid.
--
-- Every statement that ends the failure resets all four in the same statement (database.renewalRetryResetSet: the
-- clearing of payment_failed_at, the moves to the free plan, the cancellations), so a try never charges a team whose
-- failure is over. Defaulted or NULL, so existing rows need nothing; a team already past due joins through the
-- reconciler, for the tries left in its five days. No index: the pass's hourly read of the due tries scans a small
-- table.
--
-- LOCK: ADD COLUMN with a constant default, or none, is a catalog change (no rewrite since Postgres 11) under ACCESS
-- EXCLUSIVE on a small table, bounded below.
--
-- ROLLBACK: rollback/308_rollback_billing_renewal_retries.sql (the binary reverted first, and only with no try in
-- flight: see its header).

SET LOCAL lock_timeout = '5s';

ALTER TABLE organization_billing
  ADD COLUMN IF NOT EXISTS renewal_retries SMALLINT NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS renewal_retry_at TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS renewal_retry_payment_id TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS renewal_retry_claimed_at TIMESTAMPTZ;
