-- 241_site_reset_records.sql — Phase 4 step 7, cut gate 2 (an internal note
-- §4A.11, §4A.13): the Postgres record that comes BEFORE a site reset deletes anything from ClickHouse.
--
-- WHY. A site reset ("reset analytics") deletes the site's Postgres `events` in one transaction today, and
-- pulse-cdc carries the deletes to pulse.events. Once ClickHouse is the system of record
-- (INGEST_TARGET=clickhouse) Postgres `events` receives nothing, so that DELETE would erase nothing: the
-- reset becomes a ClickHouse deletion, and a ClickHouse deletion can fail, or the process die, after the
-- reset's transaction committed. So the reset writes an event_deletions row in that same transaction
-- (reason 'site_reset'), and internal/sitereset deletes against it and resumes it after a crash. It is
-- migration 240's table and worker, with one difference: a reset deletes the site's events UP TO AN
-- INSTANT, not the whole site, because the site goes on collecting.
--
-- version_through is that instant, in the ClickHouse version domain (a direct write's _version is its
-- batch's flush instant in nanoseconds): the deletion is `site_id = … AND _version <= version_through`,
-- so an event accepted after the reset carries a higher version and stays. NULL for a whole-site
-- deletion. events_done_at is when the first phase finished (the per-day state pointers, the events,
-- page_daily); state_generation_through is the highest per-day state generation the site held when that
-- phase ran, which bounds what the second phase may delete (internal/sitereset).
--
-- 🔴 A site_reset row must never be written before the cut: pulse-cdc's versions are WAL positions
-- (~1.5e12), below any nanosecond instant, so such a row would delete every row CDC ever wrote for the
-- site. internal/sitereset writes one only while ClickHouse is the system of record, and cmd/server
-- refuses INGEST_TARGET=clickhouse until the ingest cut.
--
-- THE TRIGGER (migration 240's, replaced here): a site deleted while its reset is pending turns the
-- pending row into a whole-site deletion. Without that, the unique pending index would keep the reset's
-- version bound, and the site's events written after the reset would outlive the site.
--
-- LOCK: ALTER TABLE takes ACCESS EXCLUSIVE on event_deletions only (tiny, written by the trigger on a
-- site deletion). CREATE OR REPLACE FUNCTION locks no table. lock_timeout bounds a wait behind a site
-- deletion in flight.
--
-- Idempotent: every step is guarded, so a re-run changes nothing.
--
-- ROLLBACK: rollback/241_rollback_site_reset_records.sql restores migration 240's shape. Safe while
-- ClickHouse is not the system of record (no site_reset row exists then).

SET LOCAL lock_timeout = '5s';

ALTER TABLE event_deletions ADD COLUMN IF NOT EXISTS version_through BIGINT;
ALTER TABLE event_deletions ADD COLUMN IF NOT EXISTS events_done_at TIMESTAMPTZ;
ALTER TABLE event_deletions ADD COLUMN IF NOT EXISTS state_generation_through BIGINT;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_constraint
                WHERE conname = 'event_deletions_reason_check' AND conrelid = 'event_deletions'::regclass
                  AND pg_get_constraintdef(oid) NOT LIKE '%site_reset%') THEN
        ALTER TABLE event_deletions DROP CONSTRAINT event_deletions_reason_check;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint
                    WHERE conname = 'event_deletions_reason_check' AND conrelid = 'event_deletions'::regclass) THEN
        ALTER TABLE event_deletions ADD CONSTRAINT event_deletions_reason_check
            CHECK (reason IN ('site_deleted', 'orphan', 'site_reset'));
    END IF;
    -- A reset carries its bound, and only a reset does: a whole-site row with a bound would delete too
    -- little, a reset without one would delete everything.
    IF NOT EXISTS (SELECT 1 FROM pg_constraint
                    WHERE conname = 'event_deletions_reset_bound' AND conrelid = 'event_deletions'::regclass) THEN
        ALTER TABLE event_deletions ADD CONSTRAINT event_deletions_reset_bound
            CHECK ((reason = 'site_reset') = (version_through IS NOT NULL)
                   AND (reason = 'site_reset' OR (events_done_at IS NULL AND state_generation_through IS NULL)));
    END IF;
END;
$$;

COMMENT ON COLUMN event_deletions.version_through IS
    'site_reset only: delete the site''s pulse.events rows with _version <= this (nanoseconds). NULL for a whole-site deletion. Migration 241.';
COMMENT ON COLUMN event_deletions.events_done_at IS
    'site_reset only: when the first phase (state pointers, events, page_daily) finished. The second phase (per-day state rows) runs a grace period later. Migration 241.';
COMMENT ON COLUMN event_deletions.state_generation_through IS
    'site_reset only: the highest per-day state generation the site held when the first phase ran; the second phase deletes no newer generation. Migration 241.';

-- Migration 240's function, plus: a pending reset becomes the whole-site deletion. A pending whole-site
-- row stays as it is.
CREATE OR REPLACE FUNCTION record_site_event_deletion() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO event_deletions (site_id, reason) VALUES (OLD.id, 'site_deleted')
    ON CONFLICT (site_id) WHERE completed_at IS NULL DO UPDATE
        SET reason = 'site_deleted', version_through = NULL, events_done_at = NULL,
            state_generation_through = NULL, last_error = NULL
      WHERE event_deletions.reason = 'site_reset';
    RETURN OLD;
END;
$$;
