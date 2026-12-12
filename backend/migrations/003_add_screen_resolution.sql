-- * Add screen_resolution column to events table
ALTER TABLE events ADD COLUMN IF NOT EXISTS screen_resolution TEXT;
