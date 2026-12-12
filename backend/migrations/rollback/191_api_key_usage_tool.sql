-- Rollback 191: drop the MCP tool name from usage rows.
SET lock_timeout = '5s';
ALTER TABLE api_key_usage DROP COLUMN IF EXISTS tool;
