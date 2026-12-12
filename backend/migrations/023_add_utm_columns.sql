-- * Add UTM columns to events table (if not already present)
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_name = 'events' AND column_name = 'utm_source') THEN
        ALTER TABLE events ADD COLUMN utm_source VARCHAR(255);
    END IF;
    
    IF NOT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_name = 'events' AND column_name = 'utm_medium') THEN
        ALTER TABLE events ADD COLUMN utm_medium VARCHAR(255);
    END IF;
    
    IF NOT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_name = 'events' AND column_name = 'utm_campaign') THEN
        ALTER TABLE events ADD COLUMN utm_campaign VARCHAR(255);
    END IF;
    
    IF NOT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_name = 'events' AND column_name = 'utm_term') THEN
        ALTER TABLE events ADD COLUMN utm_term VARCHAR(255);
    END IF;
    
    IF NOT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_name = 'events' AND column_name = 'utm_content') THEN
        ALTER TABLE events ADD COLUMN utm_content VARCHAR(255);
    END IF;
END;
$$;

-- * Add index for campaign reporting (if not exists)
CREATE INDEX IF NOT EXISTS idx_events_utm_source_medium_campaign ON events(site_id, utm_source, utm_medium, utm_campaign);
