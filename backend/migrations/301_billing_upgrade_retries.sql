-- 301_billing_upgrade_retries.sql: the retries of a failed upgrade charge (07-12-2026).
--
-- An upgrade charges its prorated amount as a one-off payment on the team's mandate (handleUpgrade), and Mollie retries
-- only the charges of its own subscriptions, so a failed upgrade charge used to be dropped at once while the
-- payment-failed email said the charge would be tried again. Pulse now retries it itself: up to five more times, once a
-- day, from the billing pass (internal/jobs/billing_upgrade_retry.go). These columns are that retry's state, on the
-- team's billing row beside the pending change they belong to:
--
--   upgrade_retries     how many retry charges the billing pass has made for the pending upgrade (0 to 5; the first
--                       charge is not counted).
--   upgrade_retry_at    when the billing pass next acts on it: the next retry's due time once a charge failed (24 hours
--                       after the failure), or, while the pass is charging a retry, the end of that claim's lease.
--                       NULL while a charge is with Mollie and when there is nothing to retry.
--   upgrade_payment_id  the Mollie payment of the charge the upgrade is waiting on (the first charge or a retry), once
--                       Mollie has named it; '' when none is known.
--
-- Every statement that clears or replaces the pending plan change resets all three in the same statement
-- (database.clearPendingChangeSet and upgradeRetryResetSet), so a retry never charges for a change that no longer
-- stands. Defaulted, so existing rows need nothing: a row with no failed upgrade has nothing to retry. No index: the
-- pass's hourly read of the due retries scans a small table.
--
-- LOCK: ADD COLUMN with a constant default, or none, is a catalog change (no rewrite since Postgres 11) under ACCESS
-- EXCLUSIVE on a small table, bounded below.
--
-- ROLLBACK: rollback/301_rollback_billing_upgrade_retries.sql (the binary reverted first).

SET LOCAL lock_timeout = '5s';

ALTER TABLE organization_billing
  ADD COLUMN IF NOT EXISTS upgrade_retries SMALLINT NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS upgrade_retry_at TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS upgrade_payment_id TEXT NOT NULL DEFAULT '';
