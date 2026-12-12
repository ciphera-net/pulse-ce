-- 330_billing_renewal_takeover.sql: organization_billing.renewal_takeover_at, when Pulse ended a past-due team's live
-- Mollie subscription itself to try its failed renewal (10-12-2026).
--
-- Pulse's tries of a failed renewal (migration 308) start only once Mollie has ended the team's subscription: while it
-- is live, Mollie retries the renewal itself. Mollie's test mode left two failed direct-debit renewals active with no
-- retry for 24 and 49 hours, so a renewal Mollie never retries would reach day 14 with no try at all. Now, when Mollie
-- has made no charge of the subscription for two days (since the failure, or since its own newest retry: each retry
-- starts the two days again), none is in progress and the subscription is still active, the reconciler ends the
-- subscription itself (the cancellation a Pay now makes before it charges) and the team joins
-- Pulse's tries, its five counted from that moment, the first at once (internal/jobs/billing_renewal_retry.go). The
-- move to the free plan stays on day 14 after the failure.
--
--   renewal_takeover_at  when the reconciler claimed the takeover, just before it asked Mollie to end the
--                        subscription; NULL for a team whose subscription Mollie ended itself, or that no takeover
--                        concerns. The tries count from it, and the days for them run from it, when it is set. A
--                        cancellation Mollie refused or did not answer gives the claim back (NULL again); one that went
--                        through keeps it, so a pass that stopped before the team joined lets the next pass join it
--                        counted from the takeover.
--
-- Every statement that ends the failure resets it with the tries (database.renewalRetryResetSet). NULL by default, so
-- existing rows need nothing. No index: the reconciler reads it on the row it holds.
--
-- LOCK: ADD COLUMN with no default is a catalog change (no rewrite) under ACCESS EXCLUSIVE on a small table, bounded
-- below.
--
-- ROLLBACK: rollback/330_rollback_billing_renewal_takeover.sql (the binary reverted first: this change's code reads and
-- writes the column).

SET LOCAL lock_timeout = '5s';

ALTER TABLE organization_billing
  ADD COLUMN IF NOT EXISTS renewal_takeover_at TIMESTAMPTZ;
