-- Drop unused Web Vitals columns from events table
-- These were added in 005 but never wired up in the application code
-- PageSpeed feature (059) uses its own pagespeed_checks table instead

DROP INDEX IF EXISTS idx_events_performance;
ALTER TABLE events DROP COLUMN IF EXISTS lcp;
ALTER TABLE events DROP COLUMN IF EXISTS cls;
ALTER TABLE events DROP COLUMN IF EXISTS inp;
