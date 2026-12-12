-- Rollback for 135 — drop uptime_incidents, the daily percentile columns and
-- the monitor TLS columns. Roll back 136 FIRST (order: 136 then 135).
--
-- Safe structurally: everything added is additive and has no consumer older
-- than this migration. The application must roll back FIRST — the checker
-- carrying 135's code writes incidents and TLS observations on every
-- transition/check, and the daily aggregation names the percentile columns.
--
-- What IS lost:
--   * Every incident episode, including the 90-day backfill — re-applying
--     135+136 later re-derives episodes only from whatever raw checks are
--     still inside the retention window at that time; anything older is gone
--     for good.
--   * All p50/p95 values, same re-derivation caveat.
--   * TLS observations and the notified-for watermark — dropping the watermark
--     means the expiry notification for a currently-expiring certificate will
--     fire AGAIN when 135 is re-applied. Noise, not data loss.

SET lock_timeout = '5s';

DROP TABLE IF EXISTS uptime_incidents;

ALTER TABLE uptime_daily_stats DROP COLUMN IF EXISTS p50_response_time_ms;
ALTER TABLE uptime_daily_stats DROP COLUMN IF EXISTS p95_response_time_ms;

ALTER TABLE uptime_monitors DROP COLUMN IF EXISTS tls_expires_at;
ALTER TABLE uptime_monitors DROP COLUMN IF EXISTS tls_issuer;
ALTER TABLE uptime_monitors DROP COLUMN IF EXISTS tls_checked_at;
ALTER TABLE uptime_monitors DROP COLUMN IF EXISTS tls_expiry_notified_for;

-- Without this, cmd/migrate skips the already-recorded filename forever and
-- the "re-apply" recovery path above is a silent no-op.
DELETE FROM schema_migrations WHERE filename = '135_uptime_incidents_percentiles_tls.sql';
