-- Rollback for 289_site_key.sql. Drops the column with its two constraints; every site's key is lost. A tag that
-- carries one keeps working by its address, exactly as a tag without a key does. Applying 289 again gives every site
-- a NEW key, so tags pasted with the old ones then carry a key no site has (ingest reads that as no key).
-- Only with the binary reverted first: every whole-site read (siteColumns) selects the column.
--
-- USAGE (manual, never applied by cmd/migrate):
--   psql -d your_database -f migrations/rollback/289_rollback_site_key.sql
SET lock_timeout = '5s';

ALTER TABLE sites DROP COLUMN IF EXISTS site_key;
