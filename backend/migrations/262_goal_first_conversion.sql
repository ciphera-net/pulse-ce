-- 262_goal_first_conversion.sql — the email that says a goal recorded its first conversion (copy round 9, N5; iris type
-- site_goal_first_conversion, iris migration 051; plan an internal note).
--
-- first_conversion_checked_until is how far the first-conversion sweep has read a goal's events, and whether it reads
-- them at all: the default stamps every goal created from now on with its creation instant, while a goal that existed
-- before this migration keeps NULL and is never watched (most of them converted long ago: their first conversion is
-- history, not news). ADD COLUMN first and SET DEFAULT second is what leaves the existing rows NULL.
-- first_conversion_on is the site-local day the sweep found, written once, with the cursor, in one statement.
--
-- LOCK: two nullable columns and a default are catalog-only changes; the partial index over the few watched goals is
-- small. ACCESS EXCLUSIVE on goals for both, bounded by lock_timeout.
--
-- ROLLBACK: rollback/262_rollback_goal_first_conversion.sql (the binary reverted first).

SET lock_timeout = '5s';

ALTER TABLE goals ADD COLUMN IF NOT EXISTS first_conversion_checked_until TIMESTAMPTZ;
ALTER TABLE goals ALTER COLUMN first_conversion_checked_until SET DEFAULT now();
ALTER TABLE goals ADD COLUMN IF NOT EXISTS first_conversion_on DATE;

CREATE INDEX IF NOT EXISTS idx_goals_first_conversion_watch ON goals (first_conversion_checked_until)
    WHERE first_conversion_on IS NULL AND first_conversion_checked_until IS NOT NULL;
