-- 220_events_timestamp_variable_range_index.sql — PULSE-228 (pulse-backend#939): the index
-- the planner needs to ESTIMATE a live window correctly, which none of events' 13 indexes
-- provides.
--
-- ROOT CAUSE, measured live on production (read-only, the standby, off-peak — full trace in
-- an internal note). The realtime dashboard
-- (`/dashboard?minutes=5`) builds a `[now-5min, now]` window, and GetEntryPages/GetExitPages
-- (internal/database/stats_extra.go) send it as `timestamp >= $2 AND timestamp <= $3` alongside
-- `site_id = $1 AND event_name = 'pageview' AND excluded = false AND cerberus_verdict_id IS
-- NULL`. events_y2026m10 autoanalyzes roughly every 15-20 minutes; once more than ~5 minutes
-- have passed since the last ANALYZE, the window's upper bound sits entirely ABOVE the
-- histogram's recorded maximum. Postgres can still get an accurate estimate for an
-- out-of-histogram bound, but only by calling get_actual_variable_range to read the column's
-- REAL current extreme value through an index whose LEADING column is that variable — and
-- every index on `events` leads with `site_id`, `id`, or (one case) `cerberus_verdict_id`
-- (migrations 001/037/038/043/055/085/124a/125/133/216): none leads with `timestamp` alone, so
-- get_actual_variable_range has nothing to scan and the planner falls back to assuming almost
-- nothing qualifies. Measured: **1 row estimated, 1,686 actual.** With the bind parameters
-- production actually sends (lib/pq, not a literal `now()` — a literal happens to route through
-- a different, accidentally-fine plan, which is why a hand-written EXPLAIN looked fine), that
-- 1-row estimate makes the planner pick a Nested Loop whose inner side RESCANS the whole
-- 5-minute window once per qualifying session — `Index Scan … (actual rows=1686 loops=1016)`,
-- 1,562 ms versus a 23 ms Hash Join once the estimate is right. Full EXPLAIN, both phases:
-- an internal note
--
-- THE FIX: a plain btree on `events("timestamp")`, no other columns, no partial predicate. It is
-- deliberately NOT site-scoped or pageview-scoped like idx_events_site_path_time (216) or
-- idx_events_visible (125) — those exist to be SCANNED; this one exists so
-- get_actual_variable_range has a leading-column index to consult, which works for ANY
-- `timestamp` comparison regardless of which other predicates ride along, not only the
-- entry/exit-pages shape. Reproduced locally at production's own partition scale (~300k
-- pageviews, most sessions short, ANALYZE run, then several more minutes of unanalyzed rows):
-- before this index, EXPLAIN (ANALYZE, FORMAT JSON) of the parameterized exit-pages query
-- estimates 1 row (actual 1,818) and picks a Nested Loop rescanning the window 1,711 times —
-- 913 ms. With the index built (NO re-ANALYZE), the same query's window-scan estimate moves to
-- 393 (still an underestimate, but within an order of magnitude of actual, which is what
-- get_actual_variable_range's corrected bound buys — a reasonable estimate between a real
-- current bound and the stale histogram, not an exact one) and the planner switches to a Hash
-- Join: 5.8 ms, a ~157x wall-clock improvement. The ACTUAL scan in that plan still uses
-- events_y2026m10_site_id_timestamp_idx1 (the existing site_id-leading index) — this migration's
-- index is consulted for the ESTIMATE only and is never chosen as the scan path, because it
-- carries no site_id and scanning it would mean reading every site's rows in the window.
--
-- COST, measured on the same ~300k-row reproduction partition: idx_events_timestamp_variable_range
-- is 6.6 MB (versus 35-46 MB for each of the existing site_id-leading composite indexes) —
-- roughly 13 MB per 600k rows, the production partition's rough scale. Engagement-beacon UPDATEs
-- (duration/scroll_depth/visible_duration — never `timestamp`) measured identically HOT
-- before and after this index existed (79.6% HOT-updates in both a baseline and an indexed
-- 100k-row/10k-update run on the same database) — this index carries only `timestamp`, a column
-- the beacon never writes, so it cannot turn a HOT update cold. INSERT throughput showed a
-- measurable but bounded per-row overhead (one more small index to maintain among the existing
-- 13), well inside what a dashboard-correctness fix buys back in query cost.
--
-- 🔴 LOCK. Same shape as migrations 216 and 218: a plain CREATE INDEX on a partitioned `events`
-- takes a SHARE lock on the parent and on every partition for the whole build, which blocks
-- every ingest INSERT and every engagement UPDATE until it finishes. CREATE INDEX CONCURRENTLY
-- cannot run inside cmd/migrate's per-file transaction, and PostgreSQL refuses CONCURRENTLY on a
-- partitioned parent outright. The supported route, identical to 216: one CONCURRENTLY build per
-- partition (migrations/manual/220_events_timestamp_variable_range_index.psql — cmd/migrate
-- reads only migrations/*.sql, so it never runs this), a parent index created ON ONLY (an
-- invalid placeholder), then an ATTACH of each partition's index; the parent turns valid when the
-- last partition attaches. This file's guard:
--   * index present and valid (the manual script ran): nothing to do, and nothing below takes a
--     lock on events or any partition (to_regclass/pg_index are catalog reads);
--   * index present but INVALID (a CONCURRENTLY build stopped half way): refuse;
--   * index absent and `events` larger than 64 MB: refuse, run the manual script first;
--   * index absent and `events` small (CI, dev, staging, a fresh database): build it here.
-- A refusal fails pulse-backend's migrate init container and leaves the rollout at 1 of 2
-- replicas until the script runs or the deploy is rolled back (same maxSurge 0/maxUnavailable 1
-- shape migration 216 documents). Run the manual script BEFORE the deploy.
--
-- New partitions: create_monthly_partition() (migration 063) creates them with
-- CREATE TABLE ... PARTITION OF, and PostgreSQL adds every valid parent index — this one
-- included — to a new partition automatically (an empty table, so no meaningful lock).
--
-- ROLLBACK. migrations/rollback/220_rollback_events_timestamp_variable_range_index.sql drops the
-- index; GetEntryPages/GetExitPages and every other live-window query keep working, at the
-- misestimate cost this file's header measures.

SET LOCAL lock_timeout = '5s';

DO $$
DECLARE
    idx_valid    boolean;
    events_bytes bigint;
BEGIN
    SELECT x.indisvalid INTO idx_valid
      FROM pg_index x
     WHERE x.indexrelid = to_regclass('public.idx_events_timestamp_variable_range');

    IF idx_valid IS NULL THEN
        SELECT coalesce(sum(pg_relation_size(i.inhrelid)), 0) INTO events_bytes
          FROM pg_inherits i
         WHERE i.inhparent = 'public.events'::regclass;
        IF events_bytes > 64 * 1024 * 1024 THEN
            RAISE EXCEPTION 'migration 220: events holds % MB and idx_events_timestamp_variable_range does not exist; '
                            'run migrations/manual/220_events_timestamp_variable_range_index.psql first '
                            '(a plain CREATE INDEX here would block all ingest for the whole build)',
                            events_bytes / (1024 * 1024);
        END IF;
        -- events is small enough (CI, dev, staging, a fresh database): build it directly. The
        -- ONLY branch that takes a lock on events (a plain CREATE INDEX's SHARE lock), and only
        -- because the index is genuinely missing.
        EXECUTE 'CREATE INDEX IF NOT EXISTS idx_events_timestamp_variable_range ON events ("timestamp")';
    ELSIF NOT idx_valid THEN
        RAISE EXCEPTION 'migration 220: idx_events_timestamp_variable_range exists but is INVALID '
                        '(a partition is not attached); re-run migrations/manual/220_events_timestamp_variable_range_index.psql';
    END IF;
    -- ELSE (idx_valid = true): already built and valid by the manual script. Nothing to do, and
    -- nothing above this line takes a lock on events or any partition.
END $$;
