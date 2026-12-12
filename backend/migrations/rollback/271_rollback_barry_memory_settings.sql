-- Rollback for 271_barry_memory_settings.sql. Drops Analyst's memories switch: every site goes back to undecided, so
-- the next time someone tells Analyst something worth keeping it asks again, and a site turned off in Site Settings
-- is asked too. The memories themselves (barry_notes) are untouched. Only with the binary reverted first (the
-- question setup reads the table and the memories routes write it).
--
-- USAGE (manual, never applied by cmd/migrate):
--   psql -d your_database -f migrations/rollback/271_rollback_barry_memory_settings.sql
SET lock_timeout = '5s';

DROP TABLE IF EXISTS barry_memory_settings;
