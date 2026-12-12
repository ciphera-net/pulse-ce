-- Remove 'performance.manage' from organization_roles.permissions. The string is
-- an orphan: nothing in this codebase has ever recognised it, and its presence
-- breaks role editing today.
--
-- WHAT HAPPENED. Migration 140 (PageSpeed -> Performance, the EXPAND half)
-- APPENDED 'performance.manage' to every role that carried 'pagespeed.manage' —
-- 18 rows per its own header — so that "both names authorise" across the rollout.
-- But the constant was deliberately NOT flipped: permissions.PerformanceManage in
-- internal/permissions/permissions.go still has the value "pagespeed.manage", and
-- permissions.AllPermissions is built from the constants. So the second name was
-- never added to the catalogue. It authorised nothing on the day it was written
-- and authorises nothing now — it was orphaned at birth, not orphaned by drift.
--
-- WHAT IT BREAKS. internal/api/roles.go's validateRolePermissions rejects any
-- permission that is not in AllPermissions, and the roles UI round-trips the
-- stored array on save. Every affected role therefore 400s with
--   unknown permission: performance.manage
-- the moment anyone edits it — the array the API handed the client is an array
-- the API refuses to accept back. Role editing is broken for those 18 roles.
--
-- WHY REMOVE, NOT COMPLETE THE RENAME. Completing it would mean changing the
-- constant, the validator's catalogue and the frontend's permission list, plus a
-- further data migration for roles created since 140 (they carry only the old
-- string) — churn across two repos to arrive at exactly today's behaviour, since
-- 'pagespeed.manage' is what every authorisation check reads. Removing the orphan
-- grants nothing away: no check consults it, so no role loses a capability.
-- 'pagespeed.manage' stays the durable identifier, which is what the constant's
-- own comment already says it is. That comment is corrected in the same change so
-- it no longer advertises data work this migration has just undone.
--
-- SAFE MID-ROLLOUT, IN BOTH DIRECTIONS. Neither the old pod nor the new one reads
-- 'performance.manage' — there is no release of this service in which it means
-- anything — so this can run while any image is serving.
--
-- IDEMPOTENT. array_remove on an absent element is a no-op and the predicate
-- means a re-run matches nothing.

SET lock_timeout = '5s';

UPDATE organization_roles
   SET permissions = array_remove(permissions, 'performance.manage')
 WHERE 'performance.manage' = ANY (permissions);
