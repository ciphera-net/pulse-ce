-- * Add index on session_id for faster lookups of session history
CREATE INDEX IF NOT EXISTS idx_events_session_id ON events(session_id);

-- * Add index on site_id and session_id combined for specific site session lookups
CREATE INDEX IF NOT EXISTS idx_events_site_session ON events(site_id, session_id);
