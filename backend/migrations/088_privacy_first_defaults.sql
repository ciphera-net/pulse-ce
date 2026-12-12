-- Phase 2 privacy hardening: reduce defaults for new Pulse sites
-- Existing sites keep their configured values. Site owners can opt up via dashboard.

ALTER TABLE sites ALTER COLUMN collect_geo_data SET DEFAULT 'country';
ALTER TABLE sites ALTER COLUMN data_retention_months SET DEFAULT 6;
