-- 164_daily_stats_visits.sql — the per-day VISIT count.
-- Phase 2 of the visitor-identity rebuild
-- (an internal note).
--
-- WHY. Migration 163 + PR #401 made bounce rate and duration per VISIT, but the
-- frozen daily rollup still stored only `visitors` (people) and `pageviews`. That
-- left "Pages / visit" with nothing to divide by: the rail computed
-- pageviews/visitors and the plotted per-day series did the same, so a metric whose
-- label says "per visit" was reporting pages per PERSON. Storing the day's visit
-- count fixes the headline and the series with one number, and does it without
-- surfacing "Visits" as a rail metric of its own (decision D3).
--
-- Nullable on purpose, and NULL is not zero: rows written before this migration
-- have no visit count and can only get one from a recompute
-- (`cmd/recompute-daily-stats -apply`, which the phase-2 rollout runs across the
-- retained window). A consumer that finds NULL must omit the ratio, never divide
-- by zero or fall back to `visitors` — falling back is precisely the wrong number
-- this column exists to stop reporting.

ALTER TABLE daily_stats ADD COLUMN IF NOT EXISTS visits INTEGER;
