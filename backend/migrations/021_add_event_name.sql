-- * Migration 021: Add event_name to events for custom events / goals
-- * pageview = default; custom events (e.g. signup_click, purchase) use their name

ALTER TABLE events
ADD COLUMN IF NOT EXISTS event_name TEXT NOT NULL DEFAULT 'pageview';

-- * Backfill existing rows (in case column was added without default)
UPDATE events SET event_name = 'pageview' WHERE event_name IS NULL OR event_name = '';

-- * Index for goal/event stats by site and event name over time
CREATE INDEX IF NOT EXISTS idx_events_site_event_timestamp ON events(site_id, event_name, timestamp);
