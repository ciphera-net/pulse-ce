-- Add retry tracking columns for GSC sync resilience
ALTER TABLE gsc_connections ADD COLUMN IF NOT EXISTS retry_count INT NOT NULL DEFAULT 0;
ALTER TABLE gsc_connections ADD COLUMN IF NOT EXISTS last_attempt_at TIMESTAMPTZ;
