-- Rollback for 294_gsc_fine_rows.sql. Drops the two finer Search Console tables, their partition functions and the
-- watermark; the Search page's beta loses its rows until a binary with the tables syncs them again (one full pass).
-- Today's Search page reads gsc_data, gsc_countries, gsc_devices and gsc_daily, which this does not touch.
-- Only with the binary reverted first: its sync writes the tables and its partition manager calls the functions.
--
-- USAGE (manual, never applied by cmd/migrate):
--   psql -d your_database -f migrations/rollback/294_rollback_gsc_fine_rows.sql
SET lock_timeout = '5s';

DROP TABLE IF EXISTS gsc_rows;
DROP TABLE IF EXISTS gsc_totals;
DROP FUNCTION IF EXISTS create_monthly_partition_gsc_rows(INTEGER);
DROP FUNCTION IF EXISTS create_monthly_partition_gsc_totals(INTEGER);
DROP FUNCTION IF EXISTS drop_expired_partitions_gsc_rows(INTEGER);
DROP FUNCTION IF EXISTS drop_expired_partitions_gsc_totals(INTEGER);
ALTER TABLE gsc_connections DROP COLUMN IF EXISTS gsc_fine_filled_from;
