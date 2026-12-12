-- * Data retention: per-site setting for how long raw events are kept (in months).
-- * After the retention period, old events are purged (daily_stats are preserved).

ALTER TABLE sites ADD COLUMN IF NOT EXISTS data_retention_months INT NOT NULL DEFAULT 12;

-- * Index for the retention purge job: find sites with retention enabled
CREATE INDEX IF NOT EXISTS idx_sites_data_retention ON sites(data_retention_months) WHERE data_retention_months > 0;
