-- Rollback 151: drop the day-basis marker. Note this does NOT restore UTC
-- bucketing of rows the recompute already rewrote — rolling the CODE back to
-- the UTC writer plus re-running the old aggregation for the affected window
-- is the actual restore path (the checker rewrites today/yesterday on every
-- tick; older rewritten days need cmd/recompute-uptime-daily from the
-- pre-151 build).
ALTER TABLE uptime_daily_stats DROP COLUMN IF EXISTS day_basis;
