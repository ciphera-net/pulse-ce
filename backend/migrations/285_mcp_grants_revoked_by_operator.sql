-- 285_mcp_grants_revoked_by_operator.sql — an operator can end a connected assistant from Warden.
--
-- A ninth reason on mcp_grants.revoked_reason: 'operator', written by POST /internal/admin/mcp/grants/:id/revoke
-- (Warden's API and MCP page). The vocabulary is APPEND-ONLY (192's own comment on the column): a value is added here,
-- none is removed or renamed. Before this, the only way to record an operator's revoke was 'user', which says the
-- customer disconnected it in Settings, and that would be a false line in the team's own security history.
--
-- 🔑 The constraint being replaced is the ANONYMOUS inline column CHECK that 192_mcp_oauth.sql declared on
-- `revoked_reason TEXT CHECK (revoked_reason IN (...))`. Postgres names such a constraint <table>_<column>_check, so it
-- is mcp_grants_revoked_reason_check. No other migration touches the column's constraints (grep of migrations/ for
-- mcp_grants and revoked_reason: only 192). DROP ... IF EXISTS then ADD under the same name keeps the name stable for
-- the next widening, as 284 did for opensource_applications.kind.
--
-- LOCK: ALTER TABLE ... ADD CONSTRAINT takes ACCESS EXCLUSIVE on mcp_grants and validates every row once. The table
-- holds one row per connection ever made, less the ones the daily purge removed 90 days after they ended (a few hundred
-- at most), so the scan is instant. Every existing row satisfies the new list, which is the old one plus a value.
-- mcp_grants is read on every /mcp call and every token refresh, so lock_timeout makes a blocked statement fail rather
-- than queue behind a long transaction and stall those reads.
--
-- ROLLBACK: rollback/285_rollback_mcp_grants_revoked_by_operator.sql.

SET lock_timeout = '5s';

ALTER TABLE mcp_grants DROP CONSTRAINT IF EXISTS mcp_grants_revoked_reason_check;
ALTER TABLE mcp_grants
	ADD CONSTRAINT mcp_grants_revoked_reason_check
	CHECK (revoked_reason IN (
		'user',             -- disconnected in Settings → Connected apps
		'client',           -- the assistant called /oauth/revoke
		'member_removed',   -- the approving user left the organisation
		'permission_lost',  -- the approving user no longer holds integrations.manage
		'sites_deleted',    -- every site it could read was deleted
		'refresh_reuse',    -- a retired refresh token was presented (theft signal)
		'code_replay',      -- its authorization code was redeemed twice (theft signal)
		'replaced',         -- the same user connected the same app again
		'operator'          -- an operator revoked it in Warden (285)
	));
