-- Rollback for 206_show_referrer_domains.sql.
--
-- Run by hand with psql; cmd/migrate has no down command (see the convention in
-- migrations/rollback/169_visitor_views_enabled.sql). Dropping this column must be accompanied
-- by reverting the application code that selects it — siteColumns/scanSiteRow are a lockstep
-- pair (internal/database/sites.go) and will fail to scan otherwise.

ALTER TABLE sites DROP COLUMN IF EXISTS show_referrer_domains;
