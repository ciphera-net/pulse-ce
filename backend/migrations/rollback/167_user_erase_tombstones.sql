-- Rollback for 167_user_erase_tombstones.sql
--
-- 🔴 Re-arms the resurrection race. EnsureMembership self-heals an
-- organization_members row from any still-valid session JWT (15m access / 30d
-- refresh), and without this table it cannot tell an erased user from a sync
-- gap. Do NOT roll back while the per-user erase endpoint is deployed.

DROP TABLE IF EXISTS deleted_users;
