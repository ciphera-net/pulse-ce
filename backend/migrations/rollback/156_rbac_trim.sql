-- Rollback for 156 — put the seven permission strings back on the built-in
-- roles that carried them, per the pre-156 default bundles.
--
-- ⚠️ ONLY MEANINGFUL ALONGSIDE A CODE ROLLBACK to an image that still ships
-- the seven constants. On the post-156 image they authorise nothing (nothing
-- ever checked them server-side).
--
-- Scoped to built-in roles by slug, matching what SeedBuiltinRoles gave each
-- when the set existed. Custom roles an operator granted these to are NOT
-- restored — indistinguishable from roles that never had them, and inventing
-- grants back is privilege escalation written by a rollback script; recover
-- those from the pre-156 backup if it matters.
--
-- ⚠️ organization_invitations is NOT restored — no migration in this repo ever
-- created it, so this script has no schema to recreate. It held zero rows.

SET lock_timeout = '5s';

UPDATE organization_roles
   SET permissions = permissions ||
       (SELECT COALESCE(array_agg(p), '{}') FROM unnest(
          CASE slug
            WHEN 'owner'   THEN ARRAY['sites.view','analytics.view','quarantine.view','team.view','team.invite','team.manage','org.delete']
            WHEN 'admin'   THEN ARRAY['sites.view','analytics.view','quarantine.view','team.view','team.invite','team.manage']
            WHEN 'analyst' THEN ARRAY['sites.view','analytics.view','quarantine.view','team.view']
            WHEN 'member'  THEN ARRAY['sites.view','analytics.view','quarantine.view','team.view']
            WHEN 'viewer'  THEN ARRAY['sites.view','analytics.view']
          END) AS p
         WHERE NOT (p = ANY (permissions)))
 WHERE is_builtin
   AND slug IN ('owner', 'admin', 'analyst', 'member', 'viewer');

DELETE FROM schema_migrations WHERE filename = '156_rbac_trim.sql';
