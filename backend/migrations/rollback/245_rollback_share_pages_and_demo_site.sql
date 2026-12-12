-- Rollback of 245_share_pages_and_demo_site.sql. Run only with the API image reverted: siteColumns selects
-- share_pages and is_demo, and every site read fails without them.

SET lock_timeout = '5s';

DROP INDEX IF EXISTS sites_one_demo_site;
ALTER TABLE sites DROP COLUMN IF EXISTS is_demo, DROP COLUMN IF EXISTS share_pages;
