-- Add data collection settings to sites table for privacy controls
-- These allow site owners to minimize what data is collected about their visitors

ALTER TABLE sites
ADD COLUMN IF NOT EXISTS collect_page_paths BOOLEAN DEFAULT TRUE,
ADD COLUMN IF NOT EXISTS collect_referrers BOOLEAN DEFAULT TRUE,
ADD COLUMN IF NOT EXISTS collect_device_info BOOLEAN DEFAULT TRUE,
ADD COLUMN IF NOT EXISTS collect_geo_data TEXT DEFAULT 'full',
ADD COLUMN IF NOT EXISTS collect_screen_resolution BOOLEAN DEFAULT TRUE;

-- Add comment explaining geo_data values
COMMENT ON COLUMN sites.collect_geo_data IS 'Controls geographic data collection: full (country, region, city), country (country only), none (disabled)';
