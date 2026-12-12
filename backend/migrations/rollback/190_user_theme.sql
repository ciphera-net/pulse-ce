-- Rollback 190: drop the per-user colour theme. Everyone returns to dark, which
-- is what they had before the column existed.
SET lock_timeout = '5s';
ALTER TABLE user_preferences DROP COLUMN IF EXISTS theme;
