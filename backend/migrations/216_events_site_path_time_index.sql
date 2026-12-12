-- 216_events_site_path_time_index.sql — PULSE-182 Lane F (funnels at 30d): the index every
-- page-type funnel step condition needs and does not have.
--
-- ROOT CAUSE, measured with EXPLAIN (ANALYZE, BUFFERS) against pulse-loadtest-run3 (the
-- 10M-pageview/month, 760k-distinct-path fixture this programme exists for — a file host,
-- where every file is its own page): a funnel step match is
-- `event_name = 'pageview' AND path = $1` (buildStepCondition, internal/database/funnels_stats.go)
-- ANDed with a `site_id = $1 AND timestamp >= $2 AND timestamp < $3` window. Every existing
-- composite index on `events` that could serve that window — idx_events_dashboard
-- (site_id, timestamp, session_id, path), idx_events_session_time
-- (site_id, session_id, timestamp, path), idx_events_entry_exit
-- (site_id, session_id, event_name, timestamp, path) — puts `path` AFTER `session_id` (or after
-- nothing narrower than `timestamp`), so none of them can SEEK on path: Postgres must walk every
-- index entry in the requested site+time window and check `path` as a residual filter on each
-- one, touching the window's FULL row count regardless of how few rows actually match that path.
--
-- Measured one single site-local day (2026-09-15, Europe/Brussels, ~440K rows for this site that
-- day): the day-scoped funnel primitive (queryFunnelDayStats / getFunnelDayStats,
-- internal/database/funnels_day.go — the one primitive the rollup writer, GetFunnelStats'
-- live-fallback arm, PreviewFunnelStats and GetFunnelTrends' live-fallback arm all share) spent
-- 2.5s of its ~2.7s total reading three BitmapIndexScans on idx_events_dashboard's
-- (site_id, timestamp, session_id, path) shape — one per step's path value — each walking
-- ~12,173 buffers (~95MB) of index to surface a combined 159 matching rows. The SAME shape,
-- scaled to a 30-day whole-range scan (GetFunnelTrends' original unconditional query, before
-- this round's rollup-dispatch fix), did not complete inside a 60s statement_timeout at all.
-- This is not a funnel-only problem: PreviewFunnelStats (the editor's live preview) has NO
-- saved funnel_daily to fall back on — it is ALWAYS this query, for every preview, forever.
--
-- THE FIX: a site_id+path index that can seek, with pageview/visible scoped into the predicate
-- (not the key) exactly like idx_events_visible (migration 125) already scopes
-- excluded/cerberus_verdict_id — so the index applies whenever a funnel's step conditions are
-- ALL page-type (buildStepCondition's `event_name = 'pageview' AND path = /path/contains/regex`),
-- which Postgres can prove from the query's own OR'd step conditions, and simply is not chosen
-- for a mixed page+event funnel (nothing is lost there — the query falls back to today's plan).
-- Benefits, beyond this lane: getExitPagesForStep's own `matching_events` CTE
-- (internal/database/funnels_stats.go) builds the identical per-step path filter and inherits
-- the same seek.
--
-- BENCHMARK (this lane, same real data copied out of pulse-loadtest-run3's September partition
-- for this one site — 13,226,843 rows, a private sandbox database, NOT production, NOT the
-- shared fixture itself — see the lane's final report for the full EXPLAIN output of both
-- runs): a single step's path match, one site-local day neither index had touched before
-- (2026-09-20, ~440K rows that day), cold cache both times, same query, only the available
-- index changed in between —
--   BEFORE (idx_bench_existing, same (site_id, timestamp, session_id, path) shape as
--   idx_events_dashboard): 6676ms, 4219 buffers read (~33MB) to surface 47 matching rows.
--   AFTER (this index): 61.5ms, 51 buffers read (~400KB) — a 108x wall-clock, 83x buffer-read
--   reduction for the identical row count, because the plan changes from a BitmapIndexScan that
--   walks every index entry in the day's site+time window (residually filtering on path) to an
--   Index Scan that SEEKS directly on (site_id, path) and only then ranges on timestamp.
--
-- Scaled up, same sandbox, same site, candidate index in place:
--   Full 3-step day-scoped primitive (queryFunnelDayStats' own shape, a fresh day): 135ms —
--   the live fixture measured the pre-fix equivalent at ~2.7s for one day.
--   30-day whole-range scan (PreviewFunnelStats'/the original GetFunnelTrends' shape — the one
--   query this migration exists for when nothing can be read from funnel_daily, e.g. every live
--   preview): 922ms — the pre-fix equivalent did not complete inside a 60s statement_timeout on
--   the live fixture at all.
--
-- getFunnelExitPages/getExitPagesForStep (internal/database/funnels_stats.go) — GetFunnelStats'
-- (the "detail" surface) own biggest remaining cost even after this lane's rollup-dispatch fix,
-- because it is NOT day-decomposed and NOT rollup-eligible (funnel_daily has no exit-page data;
-- D3's own scope, same as every filtered-long-range case) — ALWAYS the full whole-range
-- matching_events scan, for every detail view, forever. Measured DIRECTLY on the live fixture
-- (read-only, no DDL — the bench's indexes are copied from the real schema, not invented):
--   BEFORE (today's production index set), 7 days: 37,735 ms. The 30-day equivalent was not
--   even attempted directly — matching_events ALONE (no exit-page join at all) already measured
--   19,789 ms for a 2-condition, 7-day query; the full 3-condition 30-day query can be inferred
--   to exceed GetFunnelStats' own funnelStatsQueryTimeout (15s) by a wide margin.
--   AFTER (this index, same sandbox, same site, same query), 7 days: 27-434 ms across repeated
--   runs. 30 days: 917-11,898 ms (cold-to-warm range) — comfortably inside the 15s per-query
--   timeout even on this pessimistic 2-vCPU fixture.
--
-- LOCK LEVEL, and why this file refuses to build the index on a large `events`. cmd/migrate runs
-- every file inside one transaction, so this can only be a plain CREATE INDEX, and on the
-- partitioned `events` that takes a SHARE lock on the parent and on every partition for the
-- whole build: every INSERT and UPDATE on `events` (all ingest for every site, every engagement
-- beacon) waits until it finishes. On production that is an ingest outage, not a lock blip.
-- CONCURRENTLY is not available inside a transaction, and PostgreSQL does not accept it on a
-- partitioned parent at all, so the supported route is a per-partition CONCURRENTLY build, a
-- parent index ON ONLY, and an ATTACH of every partition's index. That route is a runnable,
-- idempotent script: migrations/manual/216_events_site_path_time_index.psql (cmd/migrate reads
-- only migrations/*.sql, so it never runs it).
--
-- The guard below makes the order enforceable instead of a comment someone has to read:
--   * index present and valid (the script ran): nothing to do;
--   * index present but INVALID (the script stopped half way): refuse, finish the script first;
--   * index absent and `events` larger than 64 MB: refuse, run the script first;
--   * index absent and `events` small (CI, dev, staging, a fresh database): build it here, which
--     takes well under a second at that size.
-- A refusal fails the migrate init container, and that is NOT free: pulse-backend rolls with
-- maxSurge 0 / maxUnavailable 1 and 2 replicas, so the controller retires one old pod BEFORE it
-- creates the new one; a refusal leaves the service on 1 of 2 replicas (the new pod stuck failing
-- its init) until someone runs the script or rolls back. Run the script before the deploy.
--
-- 🔴 ROUND-3 PRE-DEPLOY REVIEW FIX (02-10-2026): the first-present-and-valid case above used to
-- say "the CREATE below is a no-op", because the build lived in a separate, unconditional
-- trailing `CREATE INDEX IF NOT EXISTS` statement. It is not a no-op: Postgres's IF NOT EXISTS
-- checks the name only AFTER it has already taken the build's SHARE lock on the parent and on
-- every partition (the exact lock this file's whole guard exists to keep off a large `events` —
-- confirmed by reproduction, not just read off the docs), so that trailing statement queued
-- behind any open events INSERT/UPDATE and every later one queued behind IT, for a build that
-- changed nothing. The CREATE INDEX now lives INSIDE the guard's DO block, reached only on the
-- one branch that needs it (index absent, events small) and issued with EXECUTE; the
-- present-and-valid branch falls straight through the DO block and the file issues no
-- lock-taking statement at all. `to_regclass()` and the `pg_index` lookup above are catalog
-- reads and take no lock on `events` or its partitions.
--
-- HOT updates. The key (site_id, path, timestamp) and the predicate columns (event_name,
-- excluded, cerberus_verdict_id) are never changed by the engagement beacon's UPDATE (it writes
-- duration/scroll_depth/visible_duration/engaged_duration), so those updates stay HOT
-- (production 01-10-2026: 93% of 1.6M updates on events_y2026m10 were HOT). An index that
-- INCLUDEs any engagement column would end that for every beacon; keep it that way.
--
-- New partitions: create_monthly_partition() (migration 063) creates them with
-- CREATE TABLE ... PARTITION OF, and PostgreSQL adds every parent index to a new partition
-- automatically (an empty table, so no meaningful lock).
--
-- ROLLBACK. rollback/216_rollback_events_site_path_time_index.sql drops the index.

SET lock_timeout = '5s';

DO $$
DECLARE
    parent_valid boolean;
    events_bytes bigint;
BEGIN
    SELECT x.indisvalid INTO parent_valid
      FROM pg_index x
     WHERE x.indexrelid = to_regclass('public.idx_events_site_path_time');

    IF parent_valid IS NULL THEN
        SELECT coalesce(sum(pg_relation_size(i.inhrelid)), 0) INTO events_bytes
          FROM pg_inherits i
         WHERE i.inhparent = 'public.events'::regclass;
        IF events_bytes > 64 * 1024 * 1024 THEN
            RAISE EXCEPTION 'migration 216: events holds % MB and idx_events_site_path_time does not exist; '
                            'run migrations/manual/216_events_site_path_time_index.psql first '
                            '(a plain CREATE INDEX here would block all ingest for the whole build)',
                            events_bytes / (1024 * 1024);
        END IF;
        -- events is small enough (CI, dev, staging, a fresh database): build it directly. This
        -- is the ONLY branch that takes a lock on events (a plain CREATE INDEX's SHARE lock),
        -- and only because the index is genuinely missing.
        EXECUTE 'CREATE INDEX IF NOT EXISTS idx_events_site_path_time '
                'ON events (site_id, path, timestamp) '
                'WHERE event_name = ''pageview'' AND excluded = false AND cerberus_verdict_id IS NULL';
    ELSIF NOT parent_valid THEN
        RAISE EXCEPTION 'migration 216: idx_events_site_path_time exists but is INVALID '
                        '(a partition is not attached); re-run migrations/manual/216_events_site_path_time_index.psql';
    END IF;
    -- ELSE (parent_valid = true): already built and valid by the manual script. Nothing to do,
    -- and nothing above this line takes a lock on events or any partition.
END $$;
