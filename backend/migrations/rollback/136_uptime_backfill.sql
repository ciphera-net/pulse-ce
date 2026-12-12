-- Rollback for 136 — the backfill itself. Run BEFORE rollback/135.
--
-- The percentile values and backfilled episodes are derived data; clearing
-- them loses nothing that re-applying 136 cannot re-derive from raw checks
-- still inside the retention window. Episodes written LIVE by the checker
-- since 136 applied are removed too — that is the point of rolling back.

UPDATE uptime_daily_stats SET p50_response_time_ms = NULL, p95_response_time_ms = NULL;
DELETE FROM uptime_incidents;

-- Without this, cmd/migrate skips the already-recorded filename forever.
DELETE FROM schema_migrations WHERE filename = '136_uptime_backfill.sql';
