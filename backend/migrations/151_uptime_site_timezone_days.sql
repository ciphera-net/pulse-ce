-- 151: uptime daily rollups move from UTC calendar days to SITE-timezone days.
--
-- Decision 22-08-2026 (an internal note
-- design.md), which SUPERSEDES decision D5 in migration 135's header: one
-- calendar across the product — the site's — wherever the data honestly
-- supports it. Uptime supports it by RECOMPUTE, never relabeling: raw checks
-- are instants, so every day inside the 90-day check retention re-buckets
-- exactly under the site's midnight.
--
-- day_basis records which calendar bucketed each row:
--   'site' — the site's timezone at aggregation time (all rows going forward)
--   'utc'  — the pre-conversion calendar
-- Every existing row is honestly marked 'utc' here. cmd/recompute-uptime-daily
-- then re-buckets the rows whose raw checks still exist; rows older than the
-- raw retention keep 'utc' FOREVER — their checks are purged, and a summed
-- day cannot be split at a shifted midnight. The API reports the newest 'utc'
-- date in range so the UI labels the boundary instead of hiding it.
ALTER TABLE uptime_daily_stats
  ADD COLUMN day_basis TEXT NOT NULL DEFAULT 'site'
  CHECK (day_basis IN ('site', 'utc'));

UPDATE uptime_daily_stats SET day_basis = 'utc';
