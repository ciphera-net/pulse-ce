-- Cerberus: Drop old bot detection tables and columns
DROP TABLE IF EXISTS filtered_referrers;
DROP TABLE IF EXISTS blocked_events;
ALTER TABLE events DROP COLUMN IF EXISTS bot_filtered;
DROP INDEX IF EXISTS idx_events_bot_filtered;
