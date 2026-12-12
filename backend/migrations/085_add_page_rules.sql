-- Add page_rules and auto_group_dynamic_paths columns to sites
ALTER TABLE sites ADD COLUMN IF NOT EXISTS page_rules JSONB DEFAULT '[]';
ALTER TABLE sites ADD COLUMN IF NOT EXISTS auto_group_dynamic_paths BOOLEAN DEFAULT true;

-- Add raw_path and excluded columns to events
ALTER TABLE events ADD COLUMN IF NOT EXISTS raw_path TEXT DEFAULT NULL;
ALTER TABLE events ADD COLUMN IF NOT EXISTS excluded BOOLEAN DEFAULT false;

-- Partial index for fast stats queries (most events are not excluded)
CREATE INDEX IF NOT EXISTS idx_events_not_excluded
  ON events (site_id, timestamp) WHERE excluded = false;

-- Migrate existing excluded_paths to page_rules for sites that have them
UPDATE sites
SET page_rules = (
  SELECT COALESCE(
    jsonb_agg(jsonb_build_object('type', 'exclude', 'pattern', path)),
    '[]'::jsonb
  )
  FROM unnest(excluded_paths) AS path
)
WHERE excluded_paths IS NOT NULL AND array_length(excluded_paths, 1) > 0 AND page_rules = '[]';
