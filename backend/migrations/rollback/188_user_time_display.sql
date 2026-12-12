-- Rollback 188: drop the per-user time display mode. Everyone returns to site
-- time, which is what they had before the column existed.
SET lock_timeout = '5s';
ALTER TABLE user_preferences DROP COLUMN IF EXISTS time_display;
