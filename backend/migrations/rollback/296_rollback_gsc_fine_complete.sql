-- Rollback for 296_gsc_fine_complete.sql. Drops the flag; the finer tables and how far back they are filled stay.
-- Only with the binary reverted first: its sync writes the column and its list of due connections reads it.
--
-- USAGE (manual, never applied by cmd/migrate):
--   psql -d your_database -f migrations/rollback/296_rollback_gsc_fine_complete.sql
SET lock_timeout = '5s';

ALTER TABLE gsc_connections DROP COLUMN IF EXISTS gsc_fine_complete;
