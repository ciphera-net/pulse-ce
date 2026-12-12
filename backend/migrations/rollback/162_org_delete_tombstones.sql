-- Rollback 162: drop the org-deletion tombstones. EnsureMembership's guard
-- degrades gracefully (a missing table read errors and the self-heal proceeds
-- as before 162).
DROP TABLE IF EXISTS deleted_organizations;
