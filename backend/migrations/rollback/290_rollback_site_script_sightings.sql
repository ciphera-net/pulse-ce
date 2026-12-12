-- Rollback for 290_site_script_sightings.sql. Drops the table; every recorded host is lost (a host still running a
-- site's tag is recorded again by its next refused visit, once a binary that has the table runs).
-- Only with the binary reverted first: the sightings recorder writes the table and the install status reads it.
--
-- USAGE (manual, never applied by cmd/migrate):
--   psql -d your_database -f migrations/rollback/290_rollback_site_script_sightings.sql
SET lock_timeout = '5s';

DROP TABLE IF EXISTS site_script_sightings;
