-- Add duration column to events table for time-on-page tracking.
-- Populated via the metrics endpoint when a user leaves a page (visibilitychange).
-- NULL means no duration reported yet (legacy events or pre-engagement).
ALTER TABLE events ADD COLUMN IF NOT EXISTS duration DOUBLE PRECISION;
