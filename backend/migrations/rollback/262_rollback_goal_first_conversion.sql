-- Rollback of 262_goal_first_conversion.sql. Only with the binary reverted first: the first-conversion sweep reads and
-- writes both columns. A re-apply watches only the goals created after it (the default), as the first apply did.
SET lock_timeout = '5s';
DROP INDEX IF EXISTS idx_goals_first_conversion_watch;
ALTER TABLE goals DROP COLUMN IF EXISTS first_conversion_on;
ALTER TABLE goals DROP COLUMN IF EXISTS first_conversion_checked_until;
