-- * ============================================================================
-- * MIGRATION: Optimize Index Strategy for Better Performance
-- * ============================================================================
-- * This migration removes redundant indexes and creates more efficient ones
-- * that better match our query patterns.
-- * ============================================================================

-- * Step 1: Drop redundant indexes
-- * idx_events_timestamp is redundant - queries always combine with site_id
-- * (idx_events_site_timestamp covers this better)
DROP INDEX IF EXISTS idx_events_timestamp;

-- * idx_events_path becomes huge - every unique path gets indexed
-- * Instead, we'll rely on idx_events_dashboard for path lookups
DROP INDEX IF EXISTS idx_events_path;

-- * Step 2: Create covering index for common dashboard queries
-- * This index "covers" the most common dashboard query pattern:
-- * SELECT ... FROM events WHERE site_id = $1 AND timestamp >= $2 AND timestamp <= $3
-- * It includes session_id and path so the database doesn't need to look up the row
CREATE INDEX IF NOT EXISTS idx_events_covering_dashboard 
ON events(site_id, timestamp, session_id, path, event_name);

-- * Step 3: Create index for real-time queries
-- * Optimized for the GetRealtimeVisitorsCount query pattern
-- * Uses timestamp DESC to quickly find recent events
CREATE INDEX IF NOT EXISTS idx_events_realtime_recent 
ON events(site_id, timestamp DESC, session_id);

-- * Step 4: Create partial index for entry/exit page analysis
-- * Helps with DISTINCT ON (session_id) queries by indexing first/last events per session
CREATE INDEX IF NOT EXISTS idx_events_session_time 
ON events(site_id, session_id, timestamp, path);

-- * Step 5: Optimize UTM campaign index
-- * Drop the broad index and create a more targeted one
DROP INDEX IF EXISTS idx_events_utm_source_medium_campaign;

-- * Create a smaller, more efficient UTM index
-- * Only for events that actually have UTM parameters
CREATE INDEX IF NOT EXISTS idx_events_utm_campaigns 
ON events(site_id, utm_source, utm_medium, utm_campaign) 
WHERE utm_source IS NOT NULL AND utm_source != '';

-- * ============================================================================
-- * VERIFICATION QUERIES
-- * ============================================================================
-- * List remaining indexes on events table:
-- * SELECT indexname, indexdef FROM pg_indexes WHERE tablename = 'events';
-- *
-- * Check index sizes:
-- * SELECT indexrelname, pg_size_pretty(pg_relation_size(indexrelid)) as index_size
-- * FROM pg_stat_user_indexes WHERE relname = 'events';
-- *
-- * Check if indexes are being used:
-- * SELECT indexrelname, idx_scan, idx_tup_read 
-- * FROM pg_stat_user_indexes WHERE relname = 'events';
-- * ============================================================================
