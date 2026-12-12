-- 237_ingest_accepted_daily.sql — Phase 4 step 3 of the one-transactional / one-analytical database
-- programme (an internal note §4A.3, §4A.9): the accepted-events
-- counter the ingest drift check compares with ClickHouse, and the check's own verdicts.
--
-- ingest_accepted_daily. One row per (site, UTC day): how many events the ingest buffer ACCEPTED (the
-- request was answered "queued"), counted where it is accepted, independently of every write after
-- it. Each pod aggregates in memory and ADDS its counts every 10 s (internal/ingestch.PGAcceptedStore:
-- an upsert with accepted = accepted + EXCLUDED.accepted, keys in a fixed order). A pod that crashes
-- loses at most its last 10 s of counts — the check then reports "ClickHouse has more", the harmless
-- direction; "ClickHouse has fewer" is a loss and alerts (PulseIngestDriftLoss).
--
-- ingest_accepted_writers. What makes that addition EXACTLY ONCE: one row per counting process (a
-- random id per process), holding the sequence number of the last flush it applied. Every flush
-- carries (writer, seq) and adds its counts in the SAME statement that raises last_seq, only if seq
-- is above it. A flush Postgres committed but whose answer never reached the pod (a connection cut
-- after the commit, or database/sql re-sending a statement on a fresh connection) is retried with the
-- same seq and adds nothing the second time; an additive upsert alone would count it twice and read
-- as a loss. A row is rewritten on every flush of its process; rows not written for 30 days (dead
-- processes) are deleted by the next process that starts.
--
-- ingest_drift_days. The drift check's verdict for every closed day it has compared, per target: the
-- last comparison's counts. A day whose last comparison found rows missing stays in every later run
-- (and in pulse_ingest_drift_missing_rows) until a comparison finds it whole, even when it can no
-- longer be compared (a spooled batch may carry its rows) or has left the rolling window; a day never
-- compared is caught up once it can be. Written by every pod running the check (the same numbers);
-- a comparison never replaces a newer one.
--
-- day is the UTC date of the stored timestamp; nothing joins it to a site's own calendar.
--
-- NO FOREIGN KEY to sites, on purpose: creating one locks sites (a referenced table takes a SHARE ROW
-- EXCLUSIVE lock), and the drift check reads only rows whose site still exists. A deleted site's rows
-- are a few bytes each and harmless. None of the three is in the pulse_events_cdc publication (FOR
-- TABLE events).
--
-- LOCK: new tables, no foreign key: CREATE TABLE IF NOT EXISTS locks nothing else, and a re-run locks
-- nothing at all (the comments are guarded, as in 232 — TestMigration237TakesNoLockWhenAlreadyApplied).
--
-- OWNER: the migrating role (pulse_owner in production). pulse-backend's runtime credential (IN ROLE
-- pulse_app) gets INSERT/SELECT/UPDATE/DELETE from pulse_owner's default privileges on public tables
-- (pg_default_acl, measured on production 11-10-2026: pulse_owner|public|r|pulse_app=arwd), which
-- the upserts need (INSERT … ON CONFLICT DO UPDATE) and the writers' pruning (DELETE).
--
-- ROLLBACK: rollback/237_rollback_ingest_accepted_daily.sql drops all three (the binary reverted
-- first: the counter writes every 10 s from every pod).

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS ingest_accepted_daily (
    site_id    UUID        NOT NULL,
    day        DATE        NOT NULL,
    accepted   BIGINT      NOT NULL CHECK (accepted >= 0),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (site_id, day)
);

DO $$
BEGIN
    IF obj_description('public.ingest_accepted_daily'::regclass, 'pg_class') IS NULL THEN
        COMMENT ON TABLE ingest_accepted_daily IS
            'Events the ingest buffer accepted, per site and UTC day, added every 10 s by each pod (Phase 4). The drift check compares a closed day with the rows ClickHouse holds; fewer there is a loss.';
    END IF;
END;
$$;

CREATE TABLE IF NOT EXISTS ingest_accepted_writers (
    writer     UUID        PRIMARY KEY,
    last_seq   BIGINT      NOT NULL CHECK (last_seq > 0),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

DO $$
BEGIN
    IF obj_description('public.ingest_accepted_writers'::regclass, 'pg_class') IS NULL THEN
        COMMENT ON TABLE ingest_accepted_writers IS
            'One row per process counting accepted events: the sequence number of its last applied flush. A flush adds its counts to ingest_accepted_daily only in the statement that raises last_seq, so a retried flush is never added twice.';
    END IF;
END;
$$;

CREATE TABLE IF NOT EXISTS ingest_drift_days (
    target      TEXT        NOT NULL,
    day         DATE        NOT NULL,
    accepted    BIGINT      NOT NULL CHECK (accepted >= 0),
    stored      BIGINT      NOT NULL CHECK (stored >= 0),
    missing     BIGINT      NOT NULL CHECK (missing >= 0),
    excess      BIGINT      NOT NULL CHECK (excess >= 0),
    compared_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (target, day)
);

DO $$
BEGIN
    IF obj_description('public.ingest_drift_days'::regclass, 'pg_class') IS NULL THEN
        COMMENT ON TABLE ingest_drift_days IS
            'The ingest drift check''s last comparison of each closed UTC day, per target. A day with missing > 0 is compared again on every run until it is whole, and stays reported meanwhile.';
    END IF;
END;
$$;
