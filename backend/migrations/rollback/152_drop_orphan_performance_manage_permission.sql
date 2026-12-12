-- Rollback for 152 — put the orphaned 'performance.manage' string back.
--
-- ⚠️ THIS RESTORES A DEFECT, and that is the honest thing for a rollback to do:
-- it returns organization_roles to the state migration 140 left it in. While it
-- is applied, editing any affected role 400s with
--   unknown permission: performance.manage
-- because no permission catalogue in any released image contains that string
-- (see 152's header). Run it only to unwind 140 and 152 together, or to restore
-- a byte-exact pre-152 state for a comparison; there is no version of this
-- service that works better with the string present.
--
-- Scoped by 'pagespeed.manage' exactly as 140 scoped its append, so a role that
-- never had it does not acquire it here.

SET lock_timeout = '5s';

UPDATE organization_roles
   SET permissions = array_append(permissions, 'performance.manage')
 WHERE 'pagespeed.manage' = ANY (permissions)
   AND NOT ('performance.manage' = ANY (permissions));

DELETE FROM schema_migrations WHERE filename = '152_drop_orphan_performance_manage_permission.sql';
