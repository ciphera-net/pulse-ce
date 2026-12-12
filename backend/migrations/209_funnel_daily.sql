-- 209_funnel_daily.sql — the per-site-local-day funnel rollup (PULSE-182, lane F).
--
-- Design: an internal note{judge.md,design-C-free.md} §3.
-- Ruling D8 (01-10-2026 ~11:20 CEST, design doc §6a): it must work for every view, in
-- the most robust, secure and stable way for the long term. No caps, no filtered-range
-- exception for the common (unfiltered) case.
--
-- ══════════════════════════════════════════════════════════════════════════
-- 🔑 WHY A FUNNEL IS EXACTLY DAY-ADDITIVE, UNLIKE A VISIT.
-- ══════════════════════════════════════════════════════════════════════════
-- funnelScanLookahead's own header comment (internal/database/funnels_stats.go) already states
-- it: session_id is salted with the SITE-LOCAL date and rotates at the site's own midnight, so "no
-- conversion can span more than one site-local day — a conversion completes within one SESSION."
-- A funnel's chained completion is therefore exactly as day-additive as a dashboard visit, and
-- EASIER than the dashboard's own visitor problem: the unit is the SESSION, and a session never
-- repeats across days the way a vkey (COALESCE(MIN(visitor_id), session_id)) can. Sessions
-- reaching step N over [from,to] is the plain SUM of sessions reaching step N on each day in
-- range — no identity merge, no HyperLogLog, no sketch anywhere in this table.
--
-- ══════════════════════════════════════════════════════════════════════════
-- 🔑 MEDIANS MERGE EXACTLY BECAUSE THIS STORES RAW SAMPLES, NEVER A PERCENTILE.
-- ══════════════════════════════════════════════════════════════════════════
-- PERCENTILE_CONT values do not average across days (a 3-sample day and a 3000-sample day cannot
-- be recombined from their two medians alone). Concatenated raw per-transition times CAN: sort the
-- union and re-run the identical linear-interpolation PERCENTILE_CONT(0.5) uses
-- (internal/database/funnels_day.go's medianContInterp, kept byte-for-byte equivalent to
-- Postgres's own algorithm). A day's conversion count is a small fraction of its entrants by
-- construction (the chain only widens on completion, never on entry), so the array is cheap —
-- this is the audit's own reasoning for why the array approach is affordable (design-C-free.md
-- §3.2, "a day's conversion count is a small fraction of its entrants").
--
-- One row per (site, funnel, site-local day, step_no — 1-based, matching FunnelStep.Order+1 /
-- the live FunnelStats.Steps index+1). step_no=1 (the entry step) always carries empty time
-- arrays — there is no "previous step" or "entry" transition INTO the entry step itself.
--
-- ══════════════════════════════════════════════════════════════════════════
-- 🔒 PRIVACY: counts + anonymous duration samples, NO vkey, NO session_id.
-- ══════════════════════════════════════════════════════════════════════════
-- Unlike visit_rollup (which carries session_id/vkey and therefore MUST follow the site's own
-- retention purge), this table carries nothing that re-identifies a person — `reached` is a bare
-- integer and the two array columns are anonymous elapsed-second floats with no index back to any
-- session. Same shape and same reasoning as dashboard_daily/dimension_daily (migration 207):
-- retention-exempt, not purged alongside raw events. If every event behind a day's funnel numbers
-- is later purged by retention, this row simply becomes unverifiable against raw events — like
-- dashboard_daily already is — not incorrect.
--
-- ══════════════════════════════════════════════════════════════════════════
-- 🔑 THE SITE-LOCAL DAY, AGAIN. `date` is the site's LOCAL CALENDAR DAY — never UTC, exactly
--    like dashboard_daily, daily_stats, and page_daily. A per-site timezone change re-buckets
--    that site's funnel history the same way it re-buckets every other per-day rollup in this
--    product (migration 207's own header has the full landmine writeup).
-- ══════════════════════════════════════════════════════════════════════════
--
-- Written by a per-(site,day) writer function (writeFunnelsDay,
-- internal/aggregator/funnels_rollup.go), shaped to the PULSE-182 lanes contract: it runs INSIDE
-- a transaction the shared RollupWriter loop opens after taking
-- pg_advisory_xact_lock(hashtextextended('pulse:rollup:funnels:<site>:<date>', 0)) — this
-- migration does not touch rollup_state's writer-loop wiring (kind='funnels' due-list, dirty
-- marking) at all; that is the dashboard-writer lane's integration, not this one's.
--
-- Idempotent by construction: rewriting a day UPSERTs each of the funnel's current steps (guarded
-- so an unchanged step costs a read, not a write — PULSE-182 integration's unchanged-row guard,
-- the same pattern migration 207's dimension_daily/dashboard_daily/dashboard_hourly use) and then
-- PRUNES any step_no beyond the current step count, in the same transaction — so a step removed
-- by an edit (the funnel went from 5 steps to 3) leaves no stale step_no=4/5 row behind.

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS funnel_daily (
    site_id          UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    funnel_id        UUID NOT NULL REFERENCES funnels(id) ON DELETE CASCADE,
    date             DATE NOT NULL,
    step_no          SMALLINT NOT NULL,
    -- * reached: sessions chained through step 1..step_no, entering on THIS site-local day
    -- * (matches getFunnelDayStats' count{i} / the live getFunnelStatsOptimized's countN for a
    -- * single-day window) — a plain additive integer, summed across days exactly.
    reached          BIGINT NOT NULL DEFAULT 0,
    -- * from_prev_times: raw EXTRACT(EPOCH FROM (step_no.step_time - (step_no-1).step_time))
    -- * samples for sessions that reached step_no THIS day — empty for step_no=1. Concatenate
    -- * across days, then re-run PERCENTILE_CONT(0.5)'s own interpolation, to get the exact
    -- * multi-day "median time from the previous step" (FunnelStepStats.MedianStepSeconds).
    from_prev_times  DOUBLE PRECISION[] NOT NULL DEFAULT '{}',
    -- * from_entry_times: raw EXTRACT(EPOCH FROM (step_no.step_time - step_1.step_time)) samples
    -- * for the SAME population — empty for step_no=1. The step_no = (last step) case IS
    -- * FunnelStats.MedianConvertSeconds; every other step_no gives the same quantity for an
    -- * intermediate step, which the live single-funnel summary never separately exposed but the
    -- * breakdown/trend surfaces can now read for free if a future surface wants it.
    from_entry_times DOUBLE PRECISION[] NOT NULL DEFAULT '{}',
    computed_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (site_id, funnel_id, date, step_no)
);

-- GetFunnelTrends/saved-funnel reads scan "every day of one funnel in a date range" — the primary
-- key already serves this (site_id, funnel_id lead it), so no second index is needed at the
-- volumes this table reaches: funnel_daily's row count is bounded by (active funnels × steps ×
-- days), not by traffic (design-C-free.md §8: "1,500 rows at 10M, 16M AND 50M pageviews/month —
-- funnel-count-bound, not traffic"), which is why this table carries no HyperLogLog, no second
-- index, and is cheap enough to read in full for a backfill-vs-live equivalence check.

COMMENT ON TABLE funnel_daily IS
    'Site x funnel x site-local-day x step_no rollup behind every SAVED funnel''s unfiltered read (preview funnels are never persisted — they fan out the live day-scoped primitive directly, per owner ruling D8''s "every view, no caps"). Written by writeFunnelsDay (internal/aggregator/funnels_rollup.go) inside the shared dashboard-rollup writer''s per-(site,day) transaction. A funnel''s chained completion cannot span two site-local days (session_id is salted per site-local date, same fact dashboard_daily''s header documents) and the unit is the SESSION, which never repeats across days the way a visitor can — so reached is a plain additive count, no sketch needed. from_prev_times/from_entry_times are RAW elapsed-second samples, never a pre-computed percentile, so a multi-day median is exact: concatenate, then interpolate once. step_no=1 (funnel entry) always carries empty time arrays. No vkey/session_id — anonymous counts and durations only, same retention-exempt shape as dashboard_daily/dimension_daily (migration 207).';
