-- 232_ingest_spool.sql — Phase 4 step 2 of the one-transactional / one-analytical database programme
-- (an internal note §4A.1, §4A.8): the outage-only spool for
-- accepted events on their way to ClickHouse.
--
-- WHAT IT IS. One row per batch that ClickHouse could not take (an insert that failed or timed out):
-- the batch's rows (payload, JSON of internal/ingestch.Row, format 1), the _version every one of them
-- carries (batch_version: the flush instant in nanoseconds, assigned once before the first attempt)
-- and its insert_deduplication_token, so a replay writes the identical rows. EMPTY IN STEADY STATE:
-- written only during a ClickHouse outage, and drained by internal/ingestch's drainer, oldest first.
--
-- THE LEASE (claimed_until, claimed_by). A drainer claims rows with ONE committed statement
-- (UPDATE … SET claimed_until = now() + lease WHERE id IN (SELECT … ORDER BY id FOR UPDATE SKIP
-- LOCKED)), inserts them into ClickHouse holding NO Postgres transaction or connection, then deletes
-- them by id — only after ClickHouse acknowledged them — or clears its lease after a failed insert.
-- The spool shares the primary pool with the eventbuffer's flush, so a slow ClickHouse must not pin
-- connections there. A lease that expires (a drainer stalled or killed) is taken by the next claimer;
-- a batch inserted twice that way has the same key and version, and FINAL returns each row once.
-- Nothing updates a row except its lease.
--
-- WHY POSTGRES. Redis is an LRU cache with no persistence on an emptyDir and pods have no disk
-- (measured 09-10-2026, design §4A.1); Postgres is the one durable, highly available store we run.
-- It is not a copy of events: in steady state it holds nothing.
--
-- target names the ClickHouse table ('events_shadow' in step 2), so the same spool serves the cut
-- and the engagement table later. oldest_created_at is the earliest event in the batch, for step 3's
-- watermark. spooled_by is the pod, for forensics only.
--
-- NOT in the pulse_events_cdc publication (that publication is FOR TABLE events, migration 223, and
-- stays so): pulse-cdc never sees this table.
--
-- LOCK: a new table with no foreign key; CREATE TABLE IF NOT EXISTS takes no lock on any other
-- table, and a re-run takes none at all (the comment is guarded on obj_description, since COMMENT ON
-- locks the table even when it changes nothing — TestMigration232TakesNoLockWhenAlreadyApplied).
--
-- ROLLBACK: rollback/232_rollback_ingest_spool.sql drops the table, only with INGEST_SHADOW off (or
-- the binary reverted) and the table empty.

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS ingest_spool (
    id                BIGSERIAL   PRIMARY KEY,
    target            TEXT        NOT NULL,
    format            SMALLINT    NOT NULL,
    batch_version     BIGINT      NOT NULL,
    dedup_token       TEXT        NOT NULL,
    row_count         INTEGER     NOT NULL CHECK (row_count > 0),
    oldest_created_at TIMESTAMPTZ NOT NULL,
    payload           BYTEA       NOT NULL,
    spooled_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    spooled_by        TEXT        NOT NULL DEFAULT '',
    claimed_until     TIMESTAMPTZ,
    claimed_by        TEXT
);

DO $$
BEGIN
    IF obj_description('public.ingest_spool'::regclass, 'pg_class') IS NULL THEN
        COMMENT ON TABLE ingest_spool IS
            'Outage-only spool of event batches on their way to ClickHouse (Phase 4). Empty in steady state; written when a ClickHouse insert fails, drained oldest first by internal/ingestch under a lease (no transaction held across the ClickHouse call), a row deleted only after ClickHouse acknowledged it.';
    END IF;
END;
$$;
