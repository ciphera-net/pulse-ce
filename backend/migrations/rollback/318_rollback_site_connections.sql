-- Rollback for 318_site_connections.sql. Drops the table: every WordPress connection ends, and every plugin that
-- holds a status token reads "Disconnected in Pulse" from its next status read (the tag keeps printing; R212). A site
-- connects again once a binary that has the table runs.
-- Only with the binary reverted first: the connect routes, the purge and the erase step read and write the table.
--
-- USAGE (manual, never applied by cmd/migrate):
--   psql -d your_database -f migrations/rollback/318_rollback_site_connections.sql
SET lock_timeout = '5s';

DROP TABLE IF EXISTS site_connections;
