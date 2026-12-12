-- Rollback of 250_bing_sync_retries.sql. Only with the binary reverted first: the Bing syncer writes both columns on
-- every pass and the due list reads them.
--
-- It forgets the retry state: a connection parked by a passing failure stays parked until a reconnect, as before 250.
SET lock_timeout = '5s';
ALTER TABLE bing_connections DROP COLUMN IF EXISTS last_attempt_at;
ALTER TABLE bing_connections DROP COLUMN IF EXISTS retry_count;
