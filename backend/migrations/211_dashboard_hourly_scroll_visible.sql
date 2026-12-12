-- 211_dashboard_hourly_scroll_visible.sql — close the scroll/visible-duration gap in
-- dashboard_hourly (PULSE-182 hourly-exact lane, 01-10-2026).
--
-- ══════════════════════════════════════════════════════════════════════════
-- 🔴 WHY THIS EXISTS: a CLOSED hour served from dashboard_hourly (rollupHourNative,
--    internal/database/rollup_timeseries.go) returned avg_scroll_depth / avg_visible_duration
--    as NULL, while the raw hour branch it replaces (GetTimeSeriesStats' "hour" interval,
--    stats.go) computes real values for the identical hour — measured on the 10M fixture: 2 of
--    24 buckets differed. migration 207 gave dashboard_hourly no columns to carry either sum,
--    by design, at the time ("computing them would need the same expensive per-session window
--    reconstruction this rollup exists to avoid" — rollup_timeseries.go's own prior comment).
--    That tradeoff is not acceptable: a card may never report NULL where the path it replaces
--    reports a real number (F11). This migration adds the four columns the writer needs to
--    reproduce those two averages exactly; the writer and reader changes are
--    internal/aggregator/rollups.go and internal/database/rollup_timeseries.go.
-- ══════════════════════════════════════════════════════════════════════════
--
-- SHAPE: the SAME numerator/denominator pair migration 207 already uses for dashboard_daily's
-- own avg_scroll_depth/avg_visible_duration (dashboard_daily.scroll_sum/scroll_count,
-- visible_sum/visible_count) — "sum of per-visit means" and "count of non-null per-visit
-- means", NOT a raw sum over every scroll-depth beacon (207's own header comment on
-- dashboard_daily explains why: the live hour branch's session_hours CTE computes
-- AVG(scroll_depth)/AVG(visible_duration) PER (hour, session_id, visit_no) slice first, then
-- the live hour_stats CTE takes AVG(...) of THOSE per-slice means — mathematically identical
-- to SUM(slice means)/COUNT(slice means), which is exactly what these four columns store).
--
-- 🔑 NO DEFAULT, DELIBERATELY. Every row dashboard_hourly already holds was written by a writer
-- that does not populate these columns, so a bare `ALTER TABLE ADD COLUMN` with no default
-- leaves every existing row NULL in exactly the columns a post-211 writer always sets to a real
-- number (0 included — writeDashboardHourly's SUM/COUNT are COALESCEd, never NULL, for an hour
-- that has ANY row at all). NULL is therefore not "no signal that hour" here — it is "this row
-- predates the writer that knows about these columns," a shape the reader (rollup_timeseries.go,
-- narrowDispatchForHourColumns) checks for explicitly and treats as NOT CONFIRMED for the hour
-- reader, falling back to the raw branch for that closed day (and everything after it in the
-- request) rather than serving a stale NULL as though it meant "unmeasured". A CHECK constraint
-- or NOT NULL would make this migration itself a table rewrite under ACCESS EXCLUSIVE and buys
-- nothing the reader-side gate does not already cover more cheaply.
--
-- LOCK LEVEL: `ALTER TABLE ... ADD COLUMN` with no DEFAULT and no NOT NULL is a metadata-only
-- change on Postgres 11+ (this estate runs 16) — it does NOT rewrite the table's existing pages,
-- so even though it briefly takes an ACCESS EXCLUSIVE lock (as every ALTER TABLE does), that lock
-- is held only for the catalog update, not for a scan or rewrite of dashboard_hourly's rows.
-- Measured 01-10-2026: production's dashboard_hourly sits inside the same ~100 MB dimension_daily
-- footprint this lane's own migration 207/210 comments cite for the rollup tables generally (the
-- rollup tables are small today) — an ACCESS EXCLUSIVE held for a catalog-only write against a
-- table this size is sub-millisecond, not a measurable outage. `lock_timeout` is still set, same
-- as every other migration in this lane, so a run that for any reason cannot acquire it promptly
-- (a long-held lock elsewhere) fails fast and visibly rather than queuing behind production
-- traffic.
--
-- 🔴 ROUND-3 PRE-DEPLOY REVIEW FIX (02-10-2026): "briefly" above undersold it. `ADD COLUMN IF NOT
-- EXISTS` still takes that ACCESS EXCLUSIVE lock BEFORE it checks whether the column is already
-- there — IF NOT EXISTS only suppresses the error, it does not change when the lock is acquired
-- (the same mechanism as migration 216's `CREATE INDEX IF NOT EXISTS`, found in the same review).
-- Production's deploy order runs the pre-deploy script (an internal note
-- 01-predeploy-211-213.psql) to add these columns, under a short lock_timeout, BEFORE cmd/migrate
-- runs with ingest live — so by the time this file runs, every column already exists, and an
-- unconditional ALTER TABLE would still take ACCESS EXCLUSIVE on dashboard_hourly for a change
-- that does nothing. That lock also replays on the read replica via WAL and blocks reads there
-- for its duration, which a metadata-only "it's just milliseconds" framing does not excuse when
-- it is entirely avoidable. The ALTER below now runs only for whichever columns `pg_attribute`
-- says are actually missing, and is skipped completely when all four are already present —
-- `pg_attribute` is a catalog SELECT and takes no lock on dashboard_hourly itself.
--
-- BACKFILL: these columns start NULL for every historical row. Closing that gap for a date range
-- already backfilled under migration 207/208/209 is the SAME backfill command this lane already
-- documents — the writer this migration's columns feed is also the writer dashboard_daily
-- backfills through:
--
--   go run ./cmd/recompute-daily-stats -from <YYYY-MM-DD> -to <YYYY-MM-DD> [-site <uuid>] \
--       -apply -rollups
--
-- (kind defaults to every registered kind, which includes 'dashboard' — the kind that writes
-- dashboard_hourly; `-kinds dashboard` narrows it explicitly if a parallel backfill of another
-- kind is in flight). It rewrites dashboard_hourly for every (site, day) in range through the
-- exact same writeDashboardHourly path production's RollupWriter uses, so a rewritten row is
-- immediately recognizable as post-211-shaped (scroll_count/visible_count are never NULL once
-- writeDashboardHourly has touched it) and the reader's gate (narrowDispatchForHourColumns)
-- confirms it on the next request.
--
-- ROLLBACK. rollback/211_rollback_dashboard_hourly_scroll_visible.sql drops the four columns.

SET lock_timeout = '5s';

DO $$
DECLARE
    adds text[] := ARRAY[]::text[];
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_attribute
                    WHERE attrelid = 'public.dashboard_hourly'::regclass
                      AND attname = 'scroll_sum' AND NOT attisdropped) THEN
        adds := adds || 'ADD COLUMN scroll_sum DOUBLE PRECISION'::text;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_attribute
                    WHERE attrelid = 'public.dashboard_hourly'::regclass
                      AND attname = 'scroll_count' AND NOT attisdropped) THEN
        adds := adds || 'ADD COLUMN scroll_count BIGINT'::text;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_attribute
                    WHERE attrelid = 'public.dashboard_hourly'::regclass
                      AND attname = 'visible_sum' AND NOT attisdropped) THEN
        adds := adds || 'ADD COLUMN visible_sum DOUBLE PRECISION'::text;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_attribute
                    WHERE attrelid = 'public.dashboard_hourly'::regclass
                      AND attname = 'visible_count' AND NOT attisdropped) THEN
        adds := adds || 'ADD COLUMN visible_count BIGINT'::text;
    END IF;

    -- Only issue the ALTER TABLE (and take its ACCESS EXCLUSIVE lock) when at least one column is
    -- actually missing. All four already present (the normal production path, after the
    -- pre-deploy script) means this DO block takes no lock on dashboard_hourly at all.
    IF cardinality(adds) > 0 THEN
        EXECUTE 'ALTER TABLE dashboard_hourly ' || array_to_string(adds, ', ');
    END IF;
END $$;

-- The comments are metadata text, not a schema change: COMMENT ON COLUMN takes only an
-- ACCESS SHARE lock (to resolve the column), which does not conflict with ingest's
-- ROW EXCLUSIVE writes — safe to re-apply unconditionally every run.
COMMENT ON COLUMN dashboard_hourly.scroll_sum IS
    'Sum of per-(hour,visit) AVG(scroll_depth) means whose visit had at least one non-null scroll_depth beacon this hour — the SAME population and expression as dashboard_daily.scroll_sum, at the hour grain. NULL on any row written before migration 211''s writer change (pre-211-shaped); never NULL on a row writeDashboardHourly has touched since (0 is a real, COALESCEd zero, not NULL).';
COMMENT ON COLUMN dashboard_hourly.scroll_count IS
    'Count of (hour,visit) slices contributing to scroll_sum (denominator). NULL has the same pre-211 meaning as scroll_sum — the two are always NULL or both real together.';
COMMENT ON COLUMN dashboard_hourly.visible_sum IS
    'Sum of per-(hour,visit) AVG(visible_duration) means — the avg_visible_duration numerator, same shape as scroll_sum above.';
COMMENT ON COLUMN dashboard_hourly.visible_count IS
    'Count of (hour,visit) slices contributing to visible_sum (denominator), same shape as scroll_count above.';
