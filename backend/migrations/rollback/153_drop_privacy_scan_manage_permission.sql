-- Rollback for 153 — put 'privacy_scan.manage' back on the roles that migration
-- 104 and SeedBuiltinRoles gave it to.
--
-- ⚠️ ONLY MEANINGFUL ALONGSIDE A CODE ROLLBACK. Applied against the image that
-- removed the privacy scanner, this RESTORES a defect: editing any affected role
-- 400s with
--   unknown permission: privacy_scan.manage
-- because that image's permission catalogue no longer contains the string. Run it
-- only when rolling the service back to an image that still ships
-- permissions.PrivacyScanManage — that is the state it recreates.
--
-- Scoped the way migration 104 scoped its seed: the owner role gets the full
-- catalogue and the admin role gets the default admin set, both of which carried
-- this permission. A custom role that an operator granted it to individually is
-- NOT restored — this migration cannot tell such a role apart from one that never
-- had it, and inventing the grant back would be a privilege escalation written by
-- a rollback script. Those are recoverable from the pre-153 backup if it matters.

SET lock_timeout = '5s';

UPDATE organization_roles
   SET permissions = array_append(permissions, 'privacy_scan.manage')
 WHERE is_builtin
   AND slug IN ('owner', 'admin')
   AND NOT ('privacy_scan.manage' = ANY (permissions));

DELETE FROM schema_migrations WHERE filename = '153_drop_privacy_scan_manage_permission.sql';
