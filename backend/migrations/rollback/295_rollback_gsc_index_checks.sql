-- Rollback for 295_gsc_index_checks.sql. Drops the daily index checks and the connection's last check day; the Search
-- page's beta loses every page's history of Google's index, which the sync starts again one day at a time.
-- Only with the binary reverted first: its sync writes the table and reads the column.
--
-- USAGE (manual, never applied by cmd/migrate):
--   psql -d your_database -f migrations/rollback/295_rollback_gsc_index_checks.sql
SET lock_timeout = '5s';

DROP TABLE IF EXISTS gsc_index_checks;
ALTER TABLE gsc_connections DROP COLUMN IF EXISTS gsc_index_checked_on;
