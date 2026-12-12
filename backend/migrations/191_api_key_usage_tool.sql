-- 191: which MCP tool a usage row came from (24-09-2026, PULSE-40).
--
-- WHY THIS EXISTS. api_key_usage (migration 113) records what each credential
-- read, so that "our key leaked — what was pulled with it?" has an answer. It
-- keys a row by ROUTE TEMPLATE. Every MCP call is one POST to /mcp, so the
-- route alone cannot say whether a connection read a site's totals or ranked
-- its page paths. `tool` carries the tool name (get_stats, get_breakdown, …);
-- NULL on every REST row, where the route template already says it.
--
-- The OAuth-grant attribution column (mcp_grant_id, nullable, with a CHECK
-- that exactly one of api_key_id and mcp_grant_id is set) lands with the
-- grants table it references, in the M3 migration — a foreign key needs its
-- table, and a column with no writer is dead schema. Design:
-- an internal note §3.7.
--
-- ROLLBACK. rollback/191_api_key_usage_tool.sql drops the column; usage rows
-- lose only the tool name.

SET lock_timeout = '5s';

ALTER TABLE api_key_usage ADD COLUMN IF NOT EXISTS tool TEXT;
