-- Rollback 194: drop the per-connection usage index. Reads of a connection's
-- usage fall back to a scan; nothing is lost.
SET lock_timeout = '5s';

DROP INDEX IF EXISTS idx_api_key_usage_grant;
