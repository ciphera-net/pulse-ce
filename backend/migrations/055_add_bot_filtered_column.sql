-- Add bot_filtered column to events table (partitioned — propagates to all partitions)
ALTER TABLE events ADD COLUMN IF NOT EXISTS bot_filtered BOOLEAN NOT NULL DEFAULT false;

-- Partial index: only index filtered events (sparse — minimal storage overhead)
CREATE INDEX IF NOT EXISTS idx_events_bot_filtered
    ON events (site_id, timestamp) WHERE bot_filtered = true;
