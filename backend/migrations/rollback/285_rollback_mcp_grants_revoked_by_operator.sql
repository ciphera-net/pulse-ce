-- Rollback of 285_mcp_grants_revoked_by_operator.sql. Only with the binary reverted first: the operator revoke route
-- would otherwise keep writing 'operator' and every such revoke would fail the narrower CHECK.
--
-- ⚠️ The ADD CONSTRAINT below FAILS while any row has revoked_reason 'operator' (that is the guard: nothing is
-- rewritten). Both statements run in ONE transaction, so a failed ADD rolls the DROP back and the table keeps the
-- wider CHECK; outside a transaction psql would commit the DROP alone, carry on past the error and exit 0, leaving
-- mcp_grants with no CHECK at all. Decide what becomes of those rows first; this file never relabels a revocation,
-- because a reason is part of the team's security history.
--
-- USAGE (manual, never applied by cmd/migrate):
--   psql -d your_database -f migrations/rollback/285_rollback_mcp_grants_revoked_by_operator.sql
SET lock_timeout = '5s';

BEGIN;
ALTER TABLE mcp_grants DROP CONSTRAINT IF EXISTS mcp_grants_revoked_reason_check;
ALTER TABLE mcp_grants
	ADD CONSTRAINT mcp_grants_revoked_reason_check
	CHECK (revoked_reason IN (
		'user', 'client', 'member_removed', 'permission_lost', 'sites_deleted', 'refresh_reuse', 'code_replay', 'replaced'
	));
COMMIT;
