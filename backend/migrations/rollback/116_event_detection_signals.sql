-- Rollback 116: drop the ingest-time detection signal columns.
-- Safe: they are advisory corroboration inputs, not source-of-truth analytics data.
ALTER TABLE events DROP COLUMN IF EXISTS is_datacenter;
ALTER TABLE events DROP COLUMN IF EXISTS detection_score;
