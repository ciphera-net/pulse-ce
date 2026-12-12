-- Batch 4 follow-up (ruling 24-08-2026): delete the custom roles that
-- predate the RBAC trim. Migration 156's release removed every way to create,
-- edit or assign a custom role; the surviving rows were dead configuration
-- rendered read-only in the roles matrix. It was ruled that they go.
--
-- MEASURED before writing (24-08-2026): production holds exactly ONE custom
-- role — 'test role' (slug test-role, org 2c1f74ec…, site_scoped, 0 members,
-- 0 api_keys, 1 site grant; a test artifact per the 15-08 audit §4.7).
-- Staging holds one ('[QA] Analyst', 0/0/0). Recorded here because the DELETE
-- below is the only durable record of what was removed.
--
-- GUARDED, NOT ASSUMED. organization_members.role_id (migration 104) and
-- api_keys.role_id (112, ON DELETE RESTRICT) both block the delete at the FK
-- level, but a raw FK error wedges the initContainer with an opaque message.
-- The DO block below raises a NAMED error listing the offending roles instead,
-- so a rollout that hits an unexpected member- or key-bound custom role says
-- exactly what needs deciding. role_site_grants (105) cascades by design.
--
-- IDEMPOTENT: a re-run matches no rows and the guard finds no offenders.

SET lock_timeout = '5s';

DO $$
DECLARE offenders TEXT;
BEGIN
  SELECT string_agg(r.slug || ' (' ||
           (SELECT count(*) FROM organization_members m WHERE m.role_id = r.id) || ' members, ' ||
           (SELECT count(*) FROM api_keys k WHERE k.role_id = r.id) || ' api keys)', ', ')
    INTO offenders
    FROM organization_roles r
   WHERE r.is_builtin = false
     AND (EXISTS (SELECT 1 FROM organization_members m WHERE m.role_id = r.id)
       OR EXISTS (SELECT 1 FROM api_keys k WHERE k.role_id = r.id));
  IF offenders IS NOT NULL THEN
    RAISE EXCEPTION 'custom roles still held by members or api keys: % — decide their reassignment before dropping', offenders;
  END IF;
END $$;

DELETE FROM organization_roles
 WHERE is_builtin = false;
