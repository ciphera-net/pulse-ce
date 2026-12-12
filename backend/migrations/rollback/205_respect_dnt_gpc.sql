-- Rollback for 205_respect_dnt_gpc.sql.
--
-- Run by hand with psql; cmd/migrate has no down command (see the convention in
-- migrations/rollback/169_visitor_views_enabled.sql). Dropping these columns must be
-- accompanied by reverting the application code that selects them — siteColumns/scanSiteRow
-- are a lockstep pair (internal/database/sites.go) and will fail to scan otherwise.

ALTER TABLE sites
	DROP COLUMN IF EXISTS respect_dnt,
	DROP COLUMN IF EXISTS respect_gpc;
