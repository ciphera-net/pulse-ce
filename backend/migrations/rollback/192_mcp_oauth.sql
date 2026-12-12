-- Rollback 192: the MCP authorization server's storage.
--
-- ⚠️ Disconnects EVERY connected assistant: grants, their tokens and the usage
-- rows written through them are dropped. Safe only before customers connect
-- (the M6 dark launch), or deliberately as a last resort — the mcp-disabled
-- kill switch in Unleash is the ordinary off switch and loses nothing.
--
-- Order: the trigger first (it writes to mcp_grants), then the usage column and
-- its rows (api_key_id can be NOT NULL again only once no row lacks one), then
-- the tables, children before parents.

SET lock_timeout = '5s';

DROP TRIGGER IF EXISTS sites_forget_in_mcp_grants ON sites;
DROP FUNCTION IF EXISTS mcp_grants_forget_deleted_site();

ALTER TABLE api_key_usage DROP CONSTRAINT IF EXISTS api_key_usage_one_credential;
ALTER TABLE api_key_usage DROP CONSTRAINT IF EXISTS api_key_usage_mcp_grant_fk;
DELETE FROM api_key_usage WHERE api_key_id IS NULL;
DROP INDEX IF EXISTS idx_api_key_usage_grant; -- normally already gone: rollback/194 runs first
ALTER TABLE api_key_usage DROP COLUMN IF EXISTS mcp_grant_id;
ALTER TABLE api_key_usage ALTER COLUMN api_key_id SET NOT NULL;

DROP TABLE IF EXISTS mcp_tokens;
DROP TABLE IF EXISTS mcp_grants;
DROP TABLE IF EXISTS mcp_clients;
