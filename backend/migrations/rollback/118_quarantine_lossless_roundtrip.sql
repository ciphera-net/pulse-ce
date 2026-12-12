-- Rollback 118: drop the columns that make the quarantine round-trip lossless.
-- NOTE: rolling back reinstates silent data loss on quarantine/restore.
ALTER TABLE quarantined_events DROP COLUMN IF EXISTS is_datacenter;
ALTER TABLE quarantined_events DROP COLUMN IF EXISTS detection_score;
ALTER TABLE quarantined_events DROP COLUMN IF EXISTS revenue;
ALTER TABLE quarantined_events DROP COLUMN IF EXISTS excluded;
ALTER TABLE quarantined_events DROP COLUMN IF EXISTS raw_path;
