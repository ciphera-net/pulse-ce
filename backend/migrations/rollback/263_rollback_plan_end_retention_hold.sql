-- Rollback of 263_plan_end_retention_hold.sql. Only with the binary reverted first: every plan-end writer stamps both
-- columns and every retention reader reads them. A running hold is lost: the next purge then cuts at the free plan.
SET lock_timeout = '5s';
ALTER TABLE organization_billing DROP COLUMN IF EXISTS retention_hold_until;
ALTER TABLE organization_billing DROP COLUMN IF EXISTS retention_hold_plan_id;
