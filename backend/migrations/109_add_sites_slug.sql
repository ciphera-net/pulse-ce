-- Migration 109: codify the sites.slug column + its indexes
--
-- sites.slug (and idx_sites_slug / the UNIQUE idx_sites_user_slug) exist in
-- production but were never captured in a migration file — they were added
-- out-of-band. A database built purely from these migrations therefore lacked
-- the column, and ListSitesByOrganizationID (which selects sites.slug) 500'd on
-- any fresh/isolated DB. This backfills the drift so a from-scratch migrate
-- reproduces production exactly.
--
-- Strictly additive and idempotent: on production every guard is a no-op
-- (column + indexes already present); on a fresh DB it adds the column,
-- backfills slug from the domain the same way CreateSite does
-- (strings.ReplaceAll(domain, ".", "-")), enforces NOT NULL, and recreates
-- both indexes.

ALTER TABLE sites ADD COLUMN IF NOT EXISTS slug TEXT;

UPDATE sites SET slug = replace(domain, '.', '-') WHERE slug IS NULL;

ALTER TABLE sites ALTER COLUMN slug SET NOT NULL;

CREATE INDEX IF NOT EXISTS idx_sites_slug ON sites (slug);
CREATE UNIQUE INDEX IF NOT EXISTS idx_sites_user_slug ON sites (user_id, slug);
