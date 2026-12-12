-- Rollback for 241_site_reset_records.sql. Restores migration 240's trigger function and drops the
-- three reset columns and the reset constraint. Safe while ClickHouse is not the system of record
-- (INGEST_TARGET=postgres): no site_reset row exists then. After the cut it would lose the bound of
-- every pending reset — finish them first (internal/sitereset, via the event deletion worker).
--
-- USAGE (manual, never applied by cmd/migrate):
--   psql -d your_database -f migrations/rollback/241_rollback_site_reset_records.sql
SET lock_timeout = '5s';

BEGIN;
DELETE FROM event_deletions WHERE reason = 'site_reset';
CREATE OR REPLACE FUNCTION record_site_event_deletion() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO event_deletions (site_id, reason) VALUES (OLD.id, 'site_deleted')
    ON CONFLICT (site_id) WHERE completed_at IS NULL DO NOTHING;
    RETURN OLD;
END;
$$;
ALTER TABLE event_deletions DROP CONSTRAINT IF EXISTS event_deletions_reset_bound;
ALTER TABLE event_deletions DROP CONSTRAINT IF EXISTS event_deletions_reason_check;
ALTER TABLE event_deletions ADD CONSTRAINT event_deletions_reason_check CHECK (reason IN ('site_deleted', 'orphan'));
ALTER TABLE event_deletions DROP COLUMN IF EXISTS state_generation_through;
ALTER TABLE event_deletions DROP COLUMN IF EXISTS events_done_at;
ALTER TABLE event_deletions DROP COLUMN IF EXISTS version_through;
COMMIT;
