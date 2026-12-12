-- Rollback for 265_whats_new_seen.sql. Drops the column; every person's seen set is lost, so What's new shows the
-- last 14 days as new to everyone again. Only with the binary reverted first: the What's new routes read and
-- write the column.
--
-- USAGE (manual, never applied by cmd/migrate):
--   psql -d your_database -f migrations/rollback/265_rollback_whats_new_seen.sql
SET lock_timeout = '5s';

ALTER TABLE user_preferences DROP COLUMN IF EXISTS whats_new_seen;
