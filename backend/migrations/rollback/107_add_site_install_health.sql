-- Rollback for 107_add_site_install_health.sql
-- Restores the generic updated_at trigger on sites and drops the telemetry
-- columns + their index. Safe: the columns are additive and nullable.

DROP TRIGGER IF EXISTS update_sites_updated_at ON sites;
CREATE TRIGGER update_sites_updated_at BEFORE UPDATE ON sites
    FOR EACH ROW EXECUTE FUNCTION update_updated_at_column();

DROP FUNCTION IF EXISTS sites_set_updated_at();

DROP INDEX IF EXISTS idx_sites_last_event_at;

ALTER TABLE sites DROP COLUMN IF EXISTS last_event_at;
ALTER TABLE sites DROP COLUMN IF EXISTS first_event_at;
