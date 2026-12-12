-- Add bot and noise filtering setting to sites table
-- When enabled, events from known bots (User-Agent) and referrer spam domains are dropped at ingestion

ALTER TABLE sites
ADD COLUMN IF NOT EXISTS filter_bots BOOLEAN DEFAULT TRUE;

COMMENT ON COLUMN sites.filter_bots IS 'When true, events from known bots (crawlers, scrapers) and referrer spam domains are dropped. Improves accuracy. Default is true.';
