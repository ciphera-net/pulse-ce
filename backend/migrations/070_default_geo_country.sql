-- Change default geo data collection from "full" (country + city + region)
-- to "country" only. Aligns with privacy policy which states "country-level
-- location." Existing sites keep their current setting.

ALTER TABLE sites ALTER COLUMN collect_geo_data SET DEFAULT 'country';
