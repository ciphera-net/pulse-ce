-- Rollback for 169_visitor_views_enabled.sql.
--
-- Run by hand with psql; cmd/migrate has no down command (see migrations/rollback/README
-- convention). Dropping the column disables the Visitors surface for every site at once,
-- which is the intended blast radius of a rollback: the handlers read
-- sites.visitor_views_enabled and 403 when it is false, so the column's absence must be
-- accompanied by reverting the application code that selects it — siteColumns/scanSiteRow
-- are a lockstep pair and will fail to scan otherwise.

ALTER TABLE sites DROP COLUMN IF EXISTS visitor_views_enabled;
