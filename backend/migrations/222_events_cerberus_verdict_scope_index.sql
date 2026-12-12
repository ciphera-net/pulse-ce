-- 222_events_cerberus_verdict_scope_index.sql — PULSE-227 part 2 round 2 (pulse-backend#945): the
-- covering index the LATERAL anchor probe in GetReconcilableMarkedSessions needs, which migration
-- 124b's single-column idx_events_cerberus_verdict cannot serve.
--
-- 🔴 THIS REPLACES THE FILE PREVIOUSLY AT THIS NUMBER. Round 1 (a0c65959) used migration 222 for
-- idx_cerberus_scope_added_no_site, a partial index on cerberus_verdict_scope(added_at). Measured
-- on the production standby (an internal note
-- fix-945-production/), the planner never chose it: cerberus_verdict_scope holds low tens of
-- thousands of rows, well under 1 MB, and a Seq Scan over bounded_scope's own WHERE already costs
-- 34ms (8 hit + 214 read buffers) — not the problem this round fixes. Shipping an index the planner
-- does not choose is pure write-amplification, so round 2 does not keep it; this file reuses the
-- number for the index the restructured query actually uses.
--
-- ROOT CAUSE round 1 left unfixed, measured on the standby: a plain `JOIN events e ON
-- e.cerberus_verdict_id = bs.verdict_id AND e.site_id = bs.site_id AND e.session_id =
-- bs.session_id` gives the planner the CHOICE of which side of the Hash Join builds the hash
-- table, and the cold plan hashed bounded_scope (correctly small, 5,217 rows) while feeding it
-- from an Append of Bitmap Heap Scans reading `cerberus_verdict_id IS NOT NULL` across all 16
-- monthly partitions — 16,658 rows, the fleet's ENTIRE marked history — as the probe side. 12.7s
-- cold against the sweep's 8s deadline. The existing idx_events_cerberus_verdict (migration 124b,
-- `(cerberus_verdict_id) WHERE cerberus_verdict_id IS NOT NULL`) is exactly what fed that Append:
-- a single-column partial index has no way to narrow a COHORT verdict (one verdict spanning many
-- sessions — e.g. diurnal_uniformity) down to just the one session a candidate names.
--
-- THE FIX: internal/database/quarantine.go's reconcileMarkedSessionsSQL now drives the join with a
-- LATERAL (`JOIN LATERAL (SELECT e.timestamp FROM events e WHERE e.cerberus_verdict_id =
-- bs.verdict_id AND e.site_id = bs.site_id AND e.session_id = bs.session_id LIMIT 1) anchor ON
-- TRUE`) — a LIMIT inside a LATERAL subquery is a planner FENCE (Postgres cannot pull it up into a
-- flat join), so the only plan available is a Nested Loop driven by bounded_scope, probing `events`
-- once per candidate. This index is what makes that probe cheap and heap-free:
--
--   * LEADING with cerberus_verdict_id narrows almost to the exact row for the common case (a
--     non-cohort rule: one verdict, one session) before site_id/session_id are even considered.
--   * site_id, session_id narrow a COHORT verdict's probe down to just the candidate's own
--     session, never the whole cohort — the property the single-column 124b index cannot offer.
--   * timestamp is carried, not filtered on, so it is a covering column: the anchor probe reads
--     ONLY (verdict_id, site_id, session_id, timestamp), which this index can answer as an
--     index-only scan with no heap fetch at all once a partition's visibility map is current (see
--     reconciliationRebuttalMarkedOnlySQL's doc comment in quarantine.go for why `timestamp` is
--     the only column the restructured CASE still needs from the marked row).
--
-- Partial, same reasoning as 124b: cerberus_verdict_id is NULL on essentially every row, so the
-- index holds only the convictions — tens of thousands of rows, not the fleet's pageview volume.
--
-- 🔴 LOCK. Same shape as migrations 216/218/220: a plain CREATE INDEX on the partitioned `events`
-- takes a SHARE lock on the parent and on every partition for the whole build, blocking every
-- ingest INSERT and every engagement UPDATE until it finishes. CREATE INDEX CONCURRENTLY cannot
-- run inside cmd/migrate's per-file transaction, and PostgreSQL refuses CONCURRENTLY on a
-- partitioned parent outright. The supported route, identical to 216/220: one CONCURRENTLY build
-- per partition (migrations/manual/222_events_cerberus_verdict_scope_index.psql — cmd/migrate
-- reads only migrations/*.sql, so it never runs this), a parent index created ON ONLY (an invalid
-- placeholder), then an ATTACH of each partition's index; the parent turns valid when the last
-- partition attaches. This file's guard:
--   * index present and valid (the manual script ran): nothing to do, and nothing below takes a
--     lock on events or any partition (to_regclass/pg_index are catalog reads);
--   * index present but INVALID (a CONCURRENTLY build stopped half way): refuse;
--   * index absent and `events` larger than 64 MB: refuse, run the manual script first;
--   * index absent and `events` small (CI, dev, staging, a fresh database): build it here.
-- A refusal fails pulse-backend's migrate init container and leaves the rollout at 1 of 2 replicas
-- until the script runs or the deploy is rolled back. Run the manual script BEFORE the deploy.
--
-- New partitions: create_monthly_partition() (migration 063) creates them with
-- CREATE TABLE ... PARTITION OF, and PostgreSQL adds every valid parent index — this one included
-- — to a new partition automatically (an empty table, so no meaningful lock).
--
-- ROLLBACK. rollback/222_rollback_events_cerberus_verdict_scope_index.sql drops the index; the
-- sweep still works without it, at the full-Append-scan cost this file's header measures.

-- SET LOCAL, not SET: cmd/migrate runs every file on ONE pinned connection, and a plain SET
-- outlives this file's COMMIT into every later file of the same run (see migration 218's note).
SET LOCAL lock_timeout = '5s';

DO $$
DECLARE
    idx_valid    boolean;
    events_bytes bigint;
BEGIN
    SELECT x.indisvalid INTO idx_valid
      FROM pg_index x
     WHERE x.indexrelid = to_regclass('public.idx_events_cerberus_verdict_site_session');

    IF idx_valid IS NULL THEN
        SELECT coalesce(sum(pg_relation_size(i.inhrelid)), 0) INTO events_bytes
          FROM pg_inherits i
         WHERE i.inhparent = 'public.events'::regclass;
        IF events_bytes > 64 * 1024 * 1024 THEN
            RAISE EXCEPTION 'migration 222: events holds % MB and idx_events_cerberus_verdict_site_session does not exist; '
                            'run migrations/manual/222_events_cerberus_verdict_scope_index.psql first '
                            '(a plain CREATE INDEX here would block all ingest for the whole build)',
                            events_bytes / (1024 * 1024);
        END IF;
        -- events is small enough (CI, dev, staging, a fresh database): build it directly. The
        -- ONLY branch that takes a lock on events (a plain CREATE INDEX's SHARE lock), and only
        -- because the index is genuinely missing.
        EXECUTE 'CREATE INDEX IF NOT EXISTS idx_events_cerberus_verdict_site_session '
                'ON events (cerberus_verdict_id, site_id, session_id, "timestamp") '
                'WHERE cerberus_verdict_id IS NOT NULL';
    ELSIF NOT idx_valid THEN
        RAISE EXCEPTION 'migration 222: idx_events_cerberus_verdict_site_session exists but is INVALID '
                        '(a partition is not attached); re-run migrations/manual/222_events_cerberus_verdict_scope_index.psql';
    END IF;
    -- ELSE (idx_valid = true): already built and valid by the manual script. Nothing to do, and
    -- nothing above this line takes a lock on events or any partition.
END $$;
