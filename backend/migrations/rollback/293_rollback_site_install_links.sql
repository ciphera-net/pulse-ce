-- Rollback for 293_site_install_links.sql. Drops the table; every install link stops working and none can be read
-- again (a site's team makes a new one once a binary that has the table runs).
-- Only with the binary reverted first: the install link's routes read and write the table.
--
-- USAGE (manual, never applied by cmd/migrate):
--   psql -d your_database -f migrations/rollback/293_rollback_site_install_links.sql
SET lock_timeout = '5s';

DROP TABLE IF EXISTS site_install_links;
