-- Rollback for 240_event_deletions.sql. Drops the trigger on sites, its function and the record table.
-- Safe while ClickHouse is not the system of record (INGEST_TARGET=postgres): nothing reads the table
-- then, and pulse-cdc still carries every site deletion. After the cut, rolling back loses the record
-- of every site deletion the worker has not finished — run the orphan sweep afterwards.
--
-- USAGE (manual, never applied by cmd/migrate):
--   psql -d your_database -f migrations/rollback/240_rollback_event_deletions.sql
SET lock_timeout = '5s';

BEGIN;
DROP TRIGGER IF EXISTS sites_record_event_deletion ON sites;
DROP FUNCTION IF EXISTS record_site_event_deletion();
DROP TABLE IF EXISTS event_deletions;
COMMIT;
