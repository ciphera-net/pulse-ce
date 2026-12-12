-- 213_dimension_daily_page_timing.sql — PULSE-182 pages-table lane: per-PAGE time-on-page and
-- scroll-depth sum/count pairs, so GetPagesTable's rollup path can serve avg_time_on_page and
-- avg_scroll_depth without a raw-events scan.
--
-- ══════════════════════════════════════════════════════════════════════════
-- 🔴 WHY THIS EXISTS: dimension_daily's existing columns are PER-VISIT (duration_sum,
--    duration_measured_visits — dimension_rates.go's VisitDurationExpr/VisitSignalExpr), and
--    pagesTableQueryFor's avg_time_on_page / avg_scroll_depth are PER-PAGEVIEW: AVG(PageTimeExpr)
--    and AVG(scroll_depth) over every qualifying PAGEVIEW of one path, not over the whole visits
--    that touched it. Reusing duration_sum/duration_measured_visits would answer "how long did a
--    visit that touched this page last", the exact visit-vs-page scoping defect pages_table.go's
--    own header comment (internal/database/pages_table.go) already documents and works around for
--    the raw path — reusing them here would reintroduce it in the rollup.
-- ══════════════════════════════════════════════════════════════════════════
--
-- page_time_sum / page_time_count: SUM and COUNT of PageTimeExpr (internal/database/
-- dimension_rates.go) over every pageview of the path that carried a measurement, NULLs skipped —
-- additive across site-local days for the SAME reason every other numerator/denominator pair in
-- this table is (migration 207's own header: a visit, and therefore every pageview inside it,
-- never spans two site-local days, so a per-day SUM/COUNT recombines to EXACTLY the same AVG a
-- single multi-day pass over raw events would produce — no re-weighting risk, unlike a
-- mean-of-per-visit-means pair).
--
-- scroll_depth_sum / scroll_depth_count: the same shape for AVG(scroll_depth) FILTER (WHERE
-- scroll_depth IS NOT NULL), at PAGEVIEW grain — NOT dashboard_daily's scroll_sum/scroll_count,
-- which average scroll_depth PER VISIT first (a mean of means) before summing. pagesTableQueryFor
-- never groups by visit for this metric, so neither does this.
--
-- ══════════════════════════════════════════════════════════════════════════
-- 🔑 NULLABLE, NO DEFAULT — ON PURPOSE, UNLIKE EVERY OTHER COLUMN IN THIS TABLE.
-- ══════════════════════════════════════════════════════════════════════════
-- Every pre-existing dimension_daily column is `NOT NULL DEFAULT 0`: the writer has always
-- populated every dimension's row, for every day, since migration 207. These four are different —
-- they are populated ONLY for dimension = 'page' rows (internal/aggregator/rollups.go,
-- writeStandardDimension), and only from the day this migration ships and the writer change lands
-- together. A row written before that moment (or any row of a dimension other than 'page', which
-- never writes these columns at all) must read back as "not yet known", not as a fabricated zero —
-- a customer's real avg_time_on_page is never 0.00s by coincidence as often as "never measured"
-- would be. GetPagesTable's rollup dispatch checks exactly this: any 'page' row in the requested
-- closed-day range with page_time_count IS NULL (or scroll_depth_count IS NULL) means that day's
-- rollup predates this column's writer support, so the WHOLE request falls back to the raw path —
-- the same "gate failure, fall back to raw for the whole request" shape every other rollup gate in
-- this lane already uses (rollup_window.go, rollup_confirmed.go). Backfill with
-- `cmd/recompute-daily-stats -rollups` once this ships; until then, every historical day the
-- Pages tab asks for reads raw, exactly as it does today — nothing regresses, nothing is silently
-- wrong, it is simply not yet faster.
--
-- ══════════════════════════════════════════════════════════════════════════
-- LOCK LEVEL (production safety — dimension_daily is ~100 MB today, the estate notes, measured
-- 01-10-2026 ~22:00 UTC).
-- ══════════════════════════════════════════════════════════════════════════
-- `ALTER TABLE ... ADD COLUMN` with NO DEFAULT on a nullable column is a metadata-only change on
-- Postgres 11+ (this estate runs 16): it does NOT rewrite the table and does not scan existing
-- rows, because there is no value to backfill into them (NULL requires no storage computation).
-- It still takes an ACCESS EXCLUSIVE lock on dimension_daily for the duration of the DDL
-- statement itself, like any ALTER TABLE — but that duration is milliseconds, not proportional to
-- table size, so it is safe to run against the live production table without a maintenance
-- window. Four ADD COLUMNs in one statement keeps it to one lock acquisition, not four.

-- ══════════════════════════════════════════════════════════════════════════
-- 🔴 SECOND CHANGE IN THIS MIGRATION: idx_dimension_daily_site_dim_value_date.
-- ══════════════════════════════════════════════════════════════════════════
-- GetPagesTable's rollup path (internal/database/rollup_pages_table.go) fetches entries/exits/
-- timing for ONLY its ranked candidate paths — `WHERE site_id = $1 AND dimension = 'page' AND
-- date >= $2 AND date < $3 AND value = ANY($4)` (and the same shape for entry_page/exit_page) —
-- never the whole distinct-path population. Measured directly (EXPLAIN ANALYZE, BUFFERS) against
-- a synthetic fixture shaped like the 10M-pageview/month/~760k-distinct-path customer this lane
-- exists for (130,000 distinct 'page' values/day, 30 days): the EXISTING
-- idx_dimension_daily_site_dim_date (site_id, dimension, date) does NOT serve this query at all —
-- `value` is not a key column, so an index scan would have to visit every row the (site, dimension,
-- date-range) prefix matches and filter each one, which for a whole-month request is EVERY 'page'
-- row the site has, the same cost as the Seq Scan the planner correctly prefers instead (measured:
-- ~47s for 500 candidate paths over a 30-day range, on a fixture sized exactly like this lane's own
-- 10M-pageview/month target). A customer at this surface's intended scale would make GetPagesTable
-- (reader-side) exactly as slow as the raw path it exists to replace.
--
-- Leading the index on `value` instead (after site_id/dimension) turns `value = ANY($4)` into one
-- B-tree descent per candidate path rather than a scan of the whole range: re-measured on the SAME
-- synthetic fixture, WITH this index present, the identical 500-candidate/30-day query dropped from
-- ~47s to low milliseconds (index-scan buffer count several orders of magnitude smaller — tens of
-- buffers per candidate path instead of the whole table). `date` trails so one candidate's several
-- day-rows are found in one index range per value, matching this reader's own access pattern
-- exactly.
--
-- PARTIAL, not a general index on dimension_daily: `value = ANY(...)` is a GetPagesTable-only access
-- pattern today, used for exactly these three dimensions (never the other sixteen, which this
-- reader does not fetch by value at all) — WHERE dimension IN (...) keeps the index to roughly the
-- rows this one surface actually needs, not the whole table. Postgres proves a single-dimension
-- equality predicate (`dimension = 'page'`) implies membership in this IN-list on its own; no
-- special-casing is needed at the call site for the partial index to be chosen.
--
-- LOCK LEVEL: a plain (non-CONCURRENT) CREATE INDEX takes a SHARE lock on dimension_daily for the
-- build's duration — reads keep working; the rollup writer's INSERT/UPDATE/DELETE on this table
-- wait (same shape and same reasoning as migration 210's idx_visit_rollup_site_date_vkey). Measured
-- safe at dimension_daily's CURRENT production size (~100 MB, the estate notes, measured 01-10-2026) — a
-- build there is seconds, not a maintenance-window event. It is NOT necessarily cheap once THIS
-- lane's own target customer's historical backfill has already landed (the synthetic fixture above
-- alone is ~5.7M rows for three dimensions on one site): if that backfill predates this migration
-- reaching production, build the index CONCURRENTLY BY HAND first, same operational pattern
-- migration 210 documents for exactly this situation:
--
--   CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_dimension_daily_site_dim_value_date
--       ON dimension_daily (site_id, dimension, value, date)
--       WHERE dimension IN ('page', 'entry_page', 'exit_page');
--
-- and verify it (`SELECT indisvalid FROM pg_index WHERE indexrelid =
-- 'idx_dimension_daily_site_dim_value_date'::regclass`) before the next `cmd/migrate` run, whose
-- own `CREATE INDEX IF NOT EXISTS` will then see it already exists and no-op.
--
-- 🔴 ROUND-3 PRE-DEPLOY REVIEW FIX (02-10-2026): "see it already exists and no-op" above was
-- wrong about WHEN. `CREATE INDEX IF NOT EXISTS` takes its SHARE lock on dimension_daily BEFORE
-- it checks the name — exactly migration 216's defect, found in the same review — so even when
-- the CONCURRENTLY build above already finished, this file's own plain CREATE INDEX still queued
-- behind any open dimension_daily writer and then blocked the rollup writer behind IT, for a
-- build that changed nothing. It is now reached only when the index is actually absent, via
-- EXECUTE inside the guard below; the present-and-valid case issues no CREATE INDEX at all. The
-- guard also now distinguishes present-and-valid from present-and-INVALID (an interrupted
-- CONCURRENTLY build) — the old IF NOT EXISTS could not tell them apart and silently kept an
-- invalid index forever, which this guard instead refuses loudly, the same as 216's.
-- `ADD COLUMN IF NOT EXISTS` has the identical lock-before-check defect for the four columns
-- below (ACCESS EXCLUSIVE, which also replays on the read replica and blocks reads there) — same
-- fix, `pg_attribute` checked first, `EXECUTE` only for whichever columns are actually missing.

SET lock_timeout = '5s';

DO $$
DECLARE
    adds text[] := ARRAY[]::text[];
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_attribute
                    WHERE attrelid = 'public.dimension_daily'::regclass
                      AND attname = 'page_time_sum' AND NOT attisdropped) THEN
        adds := adds || 'ADD COLUMN page_time_sum DOUBLE PRECISION'::text;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_attribute
                    WHERE attrelid = 'public.dimension_daily'::regclass
                      AND attname = 'page_time_count' AND NOT attisdropped) THEN
        adds := adds || 'ADD COLUMN page_time_count BIGINT'::text;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_attribute
                    WHERE attrelid = 'public.dimension_daily'::regclass
                      AND attname = 'scroll_depth_sum' AND NOT attisdropped) THEN
        adds := adds || 'ADD COLUMN scroll_depth_sum DOUBLE PRECISION'::text;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_attribute
                    WHERE attrelid = 'public.dimension_daily'::regclass
                      AND attname = 'scroll_depth_count' AND NOT attisdropped) THEN
        adds := adds || 'ADD COLUMN scroll_depth_count BIGINT'::text;
    END IF;

    -- Only issue the ALTER TABLE (and take its ACCESS EXCLUSIVE lock) when at least one column is
    -- actually missing. All four already present (the normal production path, after the
    -- pre-deploy script) means this DO block takes no lock on dimension_daily at all.
    IF cardinality(adds) > 0 THEN
        EXECUTE 'ALTER TABLE dimension_daily ' || array_to_string(adds, ', ');
    END IF;
END $$;

DO $$
DECLARE
    idx_oid  regclass := to_regclass('public.idx_dimension_daily_site_dim_value_date');
    idx_valid boolean;
BEGIN
    IF idx_oid IS NULL THEN
        -- Absent: either the CONCURRENTLY build above was never run (small/fresh database — CI,
        -- dev, staging), or it genuinely has not happened yet. A plain CREATE INDEX's SHARE lock
        -- is only acceptable at that size, same as everywhere else in this lane.
        EXECUTE 'CREATE INDEX IF NOT EXISTS idx_dimension_daily_site_dim_value_date '
                'ON dimension_daily (site_id, dimension, value, date) '
                'WHERE dimension IN (''page'', ''entry_page'', ''exit_page'')';
    ELSE
        SELECT x.indisvalid INTO idx_valid FROM pg_index x WHERE x.indexrelid = idx_oid;
        IF NOT idx_valid THEN
            RAISE EXCEPTION 'migration 213: idx_dimension_daily_site_dim_value_date exists but is '
                            'INVALID (an interrupted CONCURRENTLY build left a half-built index '
                            'behind); DROP INDEX CONCURRENTLY idx_dimension_daily_site_dim_value_date '
                            'and re-run the CONCURRENTLY build above before the next cmd/migrate run';
        END IF;
        -- ELSE: present and valid — nothing to do, no lock taken on dimension_daily.
    END IF;
END $$;

-- The comments are metadata text, not a schema change: COMMENT ON COLUMN takes only an
-- ACCESS SHARE lock (to resolve the column), which does not conflict with ingest's
-- ROW EXCLUSIVE writes — safe to re-apply unconditionally every run.
COMMENT ON COLUMN dimension_daily.page_time_sum IS
    'SUM(PageTimeExpr) over this path''s qualifying pageviews that day, NULLs skipped. Populated ONLY for dimension=''page'' rows; NULL on every other dimension and on any ''page'' row written before this column existed. See migration 213''s header for the freshness-gate contract GetPagesTable''s rollup path checks before trusting it.';
COMMENT ON COLUMN dimension_daily.page_time_count IS
    'COUNT of this path''s pageviews that day whose PageTimeExpr was non-NULL — the avg_time_on_page denominator. Same population and NULL rules as page_time_sum.';
COMMENT ON COLUMN dimension_daily.scroll_depth_sum IS
    'SUM(scroll_depth) over this path''s pageviews that day carrying a scroll beacon, at PAGEVIEW grain (NOT dashboard_daily''s per-visit mean-of-means scroll_sum). Populated ONLY for dimension=''page'' rows; same NULL rules as page_time_sum.';
COMMENT ON COLUMN dimension_daily.scroll_depth_count IS
    'COUNT of this path''s pageviews that day carrying a scroll beacon — the avg_scroll_depth denominator. Same population and NULL rules as page_time_sum.';
