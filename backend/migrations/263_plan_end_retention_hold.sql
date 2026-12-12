-- 263_plan_end_retention_hold.sql — keep a team's older data for 30 days after a paid plan or a grant ends (ruling
-- D16, 06-11-2026; ship plan an internal note §3).
--
-- retention_hold_plan_id is the plan the team left and retention_hold_until when the hold ends. Every writer that moves
-- a team to the free plan stamps both in the same statement (database.planEndRetentionHoldSet); every reader of a
-- site's retention takes the longer of the current plan's and the held plan's while the hold runs
-- (database.siteRetentionMonths), so the purge, the rollup freeze and the mirror for pulse-daystate keep the old
-- plan's months until it ends and the free plan's after. Rows that never had a plan end keep both NULL.
--
-- LOCK: two nullable columns without a default are catalog-only changes. ACCESS EXCLUSIVE on organization_billing,
-- bounded by lock_timeout.
--
-- ROLLBACK: rollback/263_rollback_plan_end_retention_hold.sql (the binary reverted first).

SET lock_timeout = '5s';

ALTER TABLE organization_billing ADD COLUMN IF NOT EXISTS retention_hold_plan_id TEXT;
ALTER TABLE organization_billing ADD COLUMN IF NOT EXISTS retention_hold_until TIMESTAMPTZ;
