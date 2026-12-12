-- * ============================================================================
-- * MIGRATION: Add optimized index for entry/exit page LATERAL queries
-- * ============================================================================
-- * The entry/exit page queries use LATERAL joins that look up a session's
-- * first/last pageview. This index enables PostgreSQL to do an index-only
-- * scan for each LATERAL subquery: seek to (site_id, session_id, 'pageview')
-- * then read the first/last row by timestamp.
-- * ============================================================================

-- * Optimized for LATERAL: WHERE site_id = $1 AND session_id = $2 AND event_name = 'pageview'
-- * ORDER BY timestamp ASC/DESC LIMIT 1
-- * The path column is included so PostgreSQL can serve the query from the index alone.
CREATE INDEX IF NOT EXISTS idx_events_entry_exit
ON events(site_id, session_id, event_name, timestamp, path);
