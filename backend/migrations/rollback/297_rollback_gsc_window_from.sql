-- Rollback for 297_gsc_window_from.sql. Drops the day; the synced tables stay as they are.
-- Only with the binary reverted first: its sync reads and writes the column.
--
-- USAGE (manual, never applied by cmd/migrate):
--   psql -d your_database -f migrations/rollback/297_rollback_gsc_window_from.sql
SET lock_timeout = '5s';

ALTER TABLE gsc_connections DROP COLUMN IF EXISTS gsc_window_from;
