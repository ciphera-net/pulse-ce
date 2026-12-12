-- 218_visitor_month_presence_zero_index.sql — PULSE-206: the index the zero-row sweep needs.
--
-- PurgeZeroVisitorMonthPresence (internal/database/visitor_presence_purge.go) runs on every
-- daily retention pass, for every site, and looks for `active_days = 0` rows in ANY month:
--   SELECT DISTINCT vmonth FROM visitor_month_presence WHERE site_id = $1 AND active_days = 0
--   DELETE ... WHERE site_id = $1 AND vmonth = $2 AND active_days = 0 LIMIT $3
-- Without this index neither query can seek. idx_visitor_month_presence_count (migration 214)
-- is (site_id, vmonth) INCLUDE (active_days): an INCLUDEd column is carried, not ordered, so
-- `active_days = 0` is a filter applied to EVERY index entry of the site (or of the month).
-- Measured in the PULSE-206 production review against a throwaway DB at this table's own
-- design scale (one site, 2.8M rows across 7 months): the month list was a parallel seq scan of
-- 31,822 buffers (~249 MB) and 293 ms to find ONE month; forcing the count index made it worse
-- (1.49 s, ~46,000 buffers). The batch DELETE read 6,819 buffers and 587 ms to delete 2 rows
-- of one 400,000-row month. That is the site's whole retained presence volume read once a day,
-- forever, to find rows that should almost never exist.
--
-- THE FIX: a partial index holding ONLY the zero rows. The writer now deletes a row the moment
-- its own clear zeroes it (aggregator.maintainVisitorMonthPresence, same transaction), so this
-- index is empty in steady state and both sweep queries become scans bounded by the number of
-- zero rows, not by the site's row count. The predicate is the literal `active_days = 0`, the
-- same literal both sweep queries use, which is what lets the planner prove the index applies.
--
-- HOT updates: none lost. The only UPDATE this table sees changes active_days, which is already
-- an INCLUDEd column of idx_visitor_month_presence_count, so those updates were never HOT.
-- A new tuple enters this index only when it satisfies the predicate (active_days = 0).
--
-- 🔴 LOCK. A plain CREATE INDEX takes a SHARE lock on visitor_month_presence, which waits for
-- and then blocks the rollup writer's day transactions (they hold ROW EXCLUSIVE on this table
-- for a whole day's write). Same guard shape as migration 216:
--   * index present and valid (the manual script ran): nothing to do, and nothing below takes
--     a lock on the table (to_regclass and pg_index are catalog reads);
--   * index present but INVALID (a CONCURRENTLY build stopped half way): refuse;
--   * index absent and the table's heap larger than 16 MB: refuse, run
--     migrations/manual/218_visitor_month_presence_zero_index.psql first (cmd/migrate reads
--     only migrations/*.sql, so it never runs it);
--   * index absent and the table small (CI, dev, staging, a fresh database): build it here.
-- A refusal fails pulse-backend's migrate init container and leaves the rollout at 1 of 2
-- replicas until the script runs or the deploy is rolled back. Run the script BEFORE the deploy.
-- (Production on 02-10-2026: 35 MB heap, 97 MB total, 217,193 rows, 261 of them zero.)
--
-- ROLLBACK. rollback/218_rollback_visitor_month_presence_zero_index.sql drops the index. The
-- sweep still works without it, at the full-scan cost described above.

-- SET LOCAL, not SET: cmd/migrate runs every file on ONE pinned connection, and a plain SET outlives this
-- file's COMMIT into every later file of the same run (207/216/217 still do; noted in the PULSE-206 review).
SET LOCAL lock_timeout = '5s';

DO $$
DECLARE
    idx_valid  boolean;
    heap_bytes bigint;
BEGIN
    SELECT x.indisvalid INTO idx_valid
      FROM pg_index x
     WHERE x.indexrelid = to_regclass('public.idx_visitor_month_presence_zero');

    IF idx_valid IS NULL THEN
        SELECT pg_relation_size('public.visitor_month_presence'::regclass) INTO heap_bytes;
        IF heap_bytes > 16 * 1024 * 1024 THEN
            RAISE EXCEPTION 'migration 218: visitor_month_presence holds % MB and idx_visitor_month_presence_zero does not exist; '
                            'run migrations/manual/218_visitor_month_presence_zero_index.psql first '
                            '(a plain CREATE INDEX here would block the rollup writer for the whole build)',
                            heap_bytes / (1024 * 1024);
        END IF;
        -- Small table (CI, dev, staging, a fresh database): build it directly. The ONLY branch
        -- that takes a lock on visitor_month_presence, and only because the index is missing.
        EXECUTE 'CREATE INDEX IF NOT EXISTS idx_visitor_month_presence_zero '
                'ON visitor_month_presence (site_id, vmonth) WHERE active_days = 0';
    ELSIF NOT idx_valid THEN
        RAISE EXCEPTION 'migration 218: idx_visitor_month_presence_zero exists but is INVALID '
                        '(a CONCURRENTLY build did not finish); re-run migrations/manual/218_visitor_month_presence_zero_index.psql';
    END IF;
    -- ELSE (idx_valid = true): built by the manual script. Nothing to do.
END $$;
