-- Rollback 124a: drop the conviction column.
--
-- ⚠️ RUN 124b's ROLLBACK FIRST. The FK and its index reference this column.
--
-- ⚠️ AND READ THIS BEFORE RUNNING IT AT ALL. Dropping the column does not merely undo a schema
-- change: every conviction recorded in it is erased, and the corresponding verdicts in
-- cerberus_verdicts are left claiming a scope whose rows no longer say so. Convicted events become
-- visible traffic again, silently, in the customer's next dashboard load.
--
-- If the intent is to stop enforcing, set CERBERUS_MARK_DONT_DELETE=false instead. That stops NEW
-- marks and leaves the existing ones both visible and releasable. Dropping the column is the right
-- move only when the whole mechanism is being abandoned.
--
-- Note what a rollback CANNOT undo either way: daily_stats rows already written under the filter
-- are frozen and do not follow. cmd/recompute-daily-stats -apply is the only reversal, and it
-- rewrites historical figures a customer may already have exported.

SET lock_timeout = '5s';
ALTER TABLE events DROP COLUMN IF EXISTS cerberus_verdict_id;
