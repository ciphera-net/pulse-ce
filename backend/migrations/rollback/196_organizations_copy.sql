-- Rollback 196: drop the last_active_at column and Pulse's copy of teams.
-- Safe: nothing reads either yet (§7 Phase 1 — see the migration's header).
SET lock_timeout = '5s';

ALTER TABLE organization_members DROP COLUMN IF EXISTS last_active_at;
DROP TABLE IF EXISTS organizations;
