-- * Add uptime_enabled toggle to sites table
-- * When true, an auto-managed uptime monitor checks https://{site.domain}
ALTER TABLE sites ADD COLUMN uptime_enabled BOOLEAN NOT NULL DEFAULT false;

-- * Backfill: enable for sites that already have active monitors
UPDATE sites SET uptime_enabled = true
WHERE id IN (SELECT DISTINCT site_id FROM uptime_monitors WHERE enabled = true);
