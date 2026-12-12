-- 327_billing_upgrade_payment_id_nullable.sql: organization_billing.upgrade_payment_id may hold NULL (10-12-2026), the
-- first of two steps that make NULL its "no payment named" in the place of '' (R92).
--
-- The column (migration 301) is TEXT NOT NULL DEFAULT '', with '' for "none known": a sentinel where the codebase uses
-- NULL. Its readers scan it into a Go string, so a NULL written while a pod still runs the code before this change
-- would fail that pod's billing reads during a rollout. Hence two steps:
--   1. this one: the column allows NULL, and every read of it is NULL-safe (COALESCE(upgrade_payment_id, '') in
--      billingSelectColumns and in the three conditions of the upgrade retries). Nothing writes NULL yet: every write
--      still writes '' (upgradeRetryResetSet, ClaimUpgradeRetry, ScheduleUpgradeRetry) and the DEFAULT stays ''.
--   2. a later migration, once every pod reads the column NULL-safe: DEFAULT NULL, '' turned into NULL, a CHECK that
--      refuses '', and the Go field a *string.
--
-- Backward compatible: the code before this change never sees a NULL, because nothing writes one.
--
-- LOCK: DROP NOT NULL is a catalog change (no rewrite, no scan) under ACCESS EXCLUSIVE on a small table, bounded below.
--
-- ROLLBACK: rollback/327_rollback_billing_upgrade_payment_id_nullable.sql (SET NOT NULL; it fails while a row holds
-- NULL, which nothing writes in this step).

SET LOCAL lock_timeout = '5s';

ALTER TABLE organization_billing
  ALTER COLUMN upgrade_payment_id DROP NOT NULL;
