-- Rollback for 142 — remove grant_expires_on.
--
-- ORDER, if 143 is also being rolled back: run rollback/143 FIRST, then 141's, and
-- this one may run at any point among them — it reads nothing the others write.
-- The dependency that does exist runs the other way: 142's FORWARD backfill reads
-- current_period_end, which is why 142 is numbered before the migration that drops
-- that column.
--
-- WHAT IS LOST, stated plainly: the calendar date each manual grant ends.
--
-- This one is NOT re-derivable, and that is the honest difference between this file
-- and rollback/141. next_charge_on is a cache of Mollie's own answer and the
-- reconciler repopulates it on the next pass; a grant's end date exists nowhere but
-- here. Its previous home, current_period_end, is dropped by 143 — so if BOTH have
-- been applied and both are rolled back, the date is gone from the database and
-- survives only in this file's git history and the audit log
-- (action = 'admin_plan_granted', payload.period_end).
--
-- Before running this against a database where grants exist, record them:
--
--   SELECT organization_id, plan_id, grant_expires_on
--   FROM organization_billing WHERE grant_expires_on IS NOT NULL;
--
-- Reverting also returns the admin grant path to writing a grant's end date into
-- next_charge_on, which is the defect 142 exists to end: a granted org with a
-- non-empty billing_subscription_id then becomes eligible for
-- PulseBillingRenewalOverdue once that date passes. That is the cost of the
-- rollback, not a side effect of this file.

SET lock_timeout = '5s';

DROP INDEX IF EXISTS idx_organization_billing_grant_expires_on;

ALTER TABLE organization_billing
    DROP COLUMN IF EXISTS grant_expires_on;
