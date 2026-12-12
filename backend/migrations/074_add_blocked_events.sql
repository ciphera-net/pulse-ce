-- Audit log for blocked events (bots, spam, rate limits)
-- Separate from events table to avoid polluting analytics data

CREATE TABLE IF NOT EXISTS blocked_events (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    timestamp TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    reason TEXT NOT NULL,
    score INT,
    ip_hash TEXT,
    user_agent TEXT,
    screen_width INT,
    screen_height INT,
    referrer TEXT,
    path TEXT,
    country TEXT,
    language TEXT,
    timezone TEXT
);

CREATE INDEX IF NOT EXISTS idx_blocked_events_site_timestamp ON blocked_events (site_id, timestamp DESC);
CREATE INDEX IF NOT EXISTS idx_blocked_events_reason ON blocked_events (reason, timestamp DESC);
