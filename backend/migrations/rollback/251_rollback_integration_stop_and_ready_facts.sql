-- Rollback of 251_integration_stop_and_ready_facts.sql. Only with the binary reverted first: the three syncers write
-- these columns and the integration emails read them.
SET lock_timeout = '5s';
ALTER TABLE bunny_connections DROP COLUMN IF EXISTS first_synced_at;
ALTER TABLE bing_connections  DROP COLUMN IF EXISTS first_synced_at;
ALTER TABLE bunny_connections DROP COLUMN IF EXISTS parked_at;
ALTER TABLE bunny_connections DROP COLUMN IF EXISTS failure_kind;
ALTER TABLE bing_connections  DROP COLUMN IF EXISTS failure_kind;
ALTER TABLE gsc_connections   DROP COLUMN IF EXISTS failure_kind;
