-- 329_billing_upgrade_payment_id_null_for_none.sql: NULL is organization_billing.upgrade_payment_id's "no payment
-- named" (10-12-2026), the second of the two steps migration 327 began (R92).
--
-- Migration 301 made the column TEXT NOT NULL DEFAULT '', with '' for "none known": a sentinel where the codebase uses
-- NULL. 327 let it hold NULL and made every read of it NULL-safe while every write still wrote ''. With every pod on
-- that code, this step finishes it:
--   1. DEFAULT NULL, so a row inserted without the column names no payment as NULL;
--   2. every '' turned into NULL;
--   3. a CHECK that refuses '' from now on, so the sentinel cannot come back through a forgotten write.
-- The code of the same change writes NULL for none (upgradeRetryResetSet, ClaimUpgradeRetry, ScheduleUpgradeRetry),
-- asks `upgrade_payment_id IS NULL` where it asked for '', and reads the column into a *string (nil: none).
--
-- 🔴 ROLLOUT: a pod still running the code before this change writes '' for none, which the CHECK refuses: between this
-- migration (the first new pod's migrate init container) and the last old pod's exit, a billing write of such a pod
-- that resets or claims an upgrade's retry state fails, and is tried again as every billing write is (the webhook by
-- Mollie's redelivery, the billing pass at its next hour, a plan change by the person). Nothing is written wrong.
--
-- LOCK: SET DEFAULT is a catalog change; the UPDATE touches the rows holding '' (every row with no upgrade waiting on a
-- charge: the table is small); ADD CONSTRAINT reads the table once to validate it. All under ACCESS EXCLUSIVE on a small
-- table, bounded below.
--
-- ROLLBACK: rollback/329_rollback_billing_upgrade_payment_id_null_for_none.sql (the binary reverted first: the code
-- before this change reads NULL as '' and writes '').

SET LOCAL lock_timeout = '5s';

ALTER TABLE organization_billing
  ALTER COLUMN upgrade_payment_id SET DEFAULT NULL;

UPDATE organization_billing
   SET upgrade_payment_id = NULL
 WHERE upgrade_payment_id = '';

ALTER TABLE organization_billing
  ADD CONSTRAINT organization_billing_upgrade_payment_id_not_empty CHECK (upgrade_payment_id <> '');
