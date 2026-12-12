-- * Add JSONB properties column to events table for custom event metadata
-- * e.g. pulse.track('signup', { plan: 'pro', source: 'landing' })

ALTER TABLE events ADD COLUMN IF NOT EXISTS properties JSONB DEFAULT '{}';

-- * GIN index for fast JSONB lookups (key existence, containment)
CREATE INDEX IF NOT EXISTS idx_events_properties ON events USING GIN (properties);
