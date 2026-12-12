-- Remove 'privacy_scan.manage' from organization_roles.permissions. The privacy
-- scanner is gone from this service in the same release, so the string now names
-- a capability that no route, no handler and no catalogue entry recognises.
--
-- WHY IT MUST RUN IN THE SAME RELEASE AS THE CODE REMOVAL. internal/api/roles.go's
-- validateRolePermissions builds its allow-set from permissions.AllPermissions and
-- rejects anything outside it; the roles UI round-trips the stored array on save.
-- The moment permissions.PrivacyScanManage leaves AllPermissions, every role still
-- carrying the string 400s on edit with
--   unknown permission: privacy_scan.manage
-- — the API refusing an array it handed the client itself. That is exactly the
-- live defect migration 152 was written to clear for 'performance.manage'; this
-- migration exists so the privacy-scanner removal does not recreate it.
--
-- Migration 104 seeded the string into the owner and admin built-in roles of every
-- organization, and SeedBuiltinRoles has kept doing so from
-- permissions.AllPermissions / DefaultAdminPermissions ever since, so the affected
-- set is "most orgs", not a handful. The owner role is un-editable by policy
-- (UpdateOrganizationRole refuses it), so the visible break is the admin role and
-- any custom role an operator granted the permission to.
--
-- ORDERING IS THE WHOLE POINT: STRIP, THEN REMOVE, WITHIN ONE RELEASE. Migrations
-- run in the NEW pod's initContainer while the OLD pod is still serving
-- (RollingUpdate, maxUnavailable 0). The old pod's catalogue still contains the
-- constant, so it accepts an array with the string absent — a strip is invisible
-- to it. The new pod's catalogue does not, so it needs the strip to have already
-- happened. There is no ordering of these two halves that leaves a window where
-- role editing is broken, provided the strip runs first, which is what the
-- initContainer guarantees.
--
-- ⚠️ ONE RESIDUAL, BOUNDED AND SELF-DECLARED. Between this migration completing
-- and the old pod terminating, the OLD image can still write the string back:
-- UpsertOrgMemberBySlug self-heals a virgin org by calling SeedBuiltinRoles, which
-- reads the old image's AllPermissions. That requires an organization with NO
-- built-in roles to be synced inside the rollout window (tens of seconds). It
-- cannot be closed from inside one release — only the old image's writer could,
-- and it is the thing being replaced. If it happens, the symptom is the 400 above
-- on that one org's admin role, and the fix is to re-run this statement; it is
-- idempotent and scoped, so a re-run touches only rows that still carry the string.
--
-- NOT A DATA DROP. privacy_scan_config and privacy_scan_results are untouched here
-- by design — this release removes the consumer, and the tables are dropped by a
-- later migration once no rollback target reads them.
--
-- NO CAPABILITY IS REVOKED. Nothing in this image authorises on the string, so a
-- role losing it loses nothing it could still exercise.
--
-- IDEMPOTENT. array_remove on an absent element is a no-op and the predicate means
-- a re-run matches nothing.

SET lock_timeout = '5s';

UPDATE organization_roles
   SET permissions = array_remove(permissions, 'privacy_scan.manage')
 WHERE 'privacy_scan.manage' = ANY (permissions);
