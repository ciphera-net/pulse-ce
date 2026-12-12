-- Rollback for 181_default_geo_full.sql.
--
-- Run by hand with psql; cmd/migrate has no down command (migrations/rollback/README).
--
-- 🔴 IT CANNOT UNDO THE DATA. The UPDATE in 181 recorded no prior value, and the geo
-- detail collected while the setting was 'full' has already been resolved at the edge
-- from IP addresses that were then discarded — there is nothing to un-collect and no
-- record of which sites were previously 'country'. Restoring their setting means
-- naming them (two sites as of 10-09-2026, named in our own record of that day), and any
-- site created after 181 landed chose nothing and should keep 'full'.
--
-- Reverting the default alone (without also reverting database.CreateSite's literal)
-- changes nothing for new sites, for the reason 181's own comment gives.

ALTER TABLE sites ALTER COLUMN collect_geo_data SET DEFAULT 'country';
ALTER TABLE sites ALTER COLUMN collect_geo_data DROP NOT NULL;

-- Named restore, if that is what is wanted (psql -v sites="'one.example','two.example'" -f):
-- UPDATE sites SET collect_geo_data = 'country'
--  WHERE domain IN (:sites);
