-- 194: the index behind "what did this connection read?" (24-09-2026, PULSE-41).
--
-- ITS OWN FILE, like 125 and for the same reason. CREATE INDEX takes SHARE on
-- api_key_usage for as long as the build scans the table: reads continue,
-- INSERTs wait. As the first statement of its own transaction that is ALL it
-- takes; left in 192 it would have run under 192's ACCESS EXCLUSIVE and blocked
-- reads too. CREATE INDEX CONCURRENTLY is not available because cmd/migrate
-- wraps every file in one transaction (125's header says so, so nobody "fixes"
-- the runner by accident).
--
-- It is cheap NOW — production held 957 rows on 24-09-2026 — and it only gets
-- more expensive, which is the argument for building it at this size. The
-- partial predicate keeps it to MCP rows only; the connection-scoped reads say
-- `WHERE mcp_grant_id = $1`, which implies it.
--
-- ROLLBACK. rollback/194_mcp_oauth_usage_index.sql drops the index.

SET lock_timeout = '5s';

CREATE INDEX IF NOT EXISTS idx_api_key_usage_grant
    ON api_key_usage (mcp_grant_id, occurred_at DESC) WHERE mcp_grant_id IS NOT NULL;
