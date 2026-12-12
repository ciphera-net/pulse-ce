-- Rollback for 269_site_quiet_after.sql. Drops the column; every site's measured threshold is lost (the notifier
-- measures them again within an hour of a binary that has the column). Only with the binary reverted first: every
-- whole-site read (siteColumns) selects the column.
--
-- USAGE (manual, never applied by cmd/migrate):
--   psql -d your_database -f migrations/rollback/269_rollback_site_quiet_after.sql
SET lock_timeout = '5s';

ALTER TABLE sites DROP COLUMN IF EXISTS quiet_after_hours;
