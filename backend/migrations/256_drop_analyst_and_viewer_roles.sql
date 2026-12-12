-- 256_drop_analyst_and_viewer_roles.sql: delete the built-in Analyst and Viewer roles (migration 106). A team's roles
-- are owner, admin and member (settings overhaul R1, an internal note): nothing
-- has offered Analyst or Viewer since the pre-launch triage (batch 4), new teams never got them
-- (seedBuiltinRolesTx seeds the three), and GET /api/v1/roles, readable by every member since #1253, listed them to
-- the teams that still had the rows.
--
-- MEASURED before writing (production, read only, 07-11-2026 00:52 UTC): Analyst and Viewer exist in 3 teams, held by
-- 0 members; 5 API keys point at a Viewer row, all 5 revoked; 0 site grants on either; each of the 3 teams has its
-- built-in Member role (36 teams, each with owner, admin and member).
--
-- WHAT IT DOES, in one transaction (cmd/migrate wraps each file in one):
--   1. Refuses, with a named error, when a member still holds Analyst or Viewer (deleting the role would strand them,
--      and organization_members.role_id would refuse the delete anyway with an opaque FK error), or when a key on one
--      of them belongs to a team with no built-in Member role to move it to.
--   2. Moves every API key on a team's Analyst or Viewer role to that team's built-in Member role, the role a key
--      made without one gets (apikey_handlers.go, apiKeyReadRoleSlug). api_keys.role_id is ON DELETE RESTRICT, so
--      the delete below needs it. A key's role grants nothing a key surface checks (it reads the sites in its scope
--      whatever its role), and the 5 measured keys are revoked.
--   3. Deletes the two roles. role_site_grants on them go by their ON DELETE CASCADE (there are none).
--
-- Matched by slug on built-in rows: slug is the role's identity within a team (UNIQUE (organization_id, slug)), and
-- custom roles are gone since 157.
--
-- IDEMPOTENT: a second run finds no Analyst or Viewer row, so the guard passes, and the move and the delete match
-- nothing.
--
-- LOCK: row locks on 5 api_keys rows and 6 organization_roles rows; the deletes' foreign-key checks take ROW SHARE on
-- organization_members and api_keys and delete nothing there. No table-level lock beyond what any write takes.
--
-- ROLLBACK: rollback/256_rollback_drop_analyst_and_viewer_roles.sql. The deleted rows are not restored; nothing reads
-- them, and the binary before this one works without them.

SET LOCAL lock_timeout = '5s';

DO $$
DECLARE
    held     TEXT;
    homeless TEXT;
BEGIN
    SELECT string_agg(r.organization_id::text || ' ' || r.slug || ' (' || n.members || ' members)', ', ')
      INTO held
      FROM organization_roles r
      CROSS JOIN LATERAL (SELECT count(*) AS members FROM organization_members m WHERE m.role_id = r.id) n
     WHERE r.is_builtin AND r.slug IN ('analyst', 'viewer') AND n.members > 0;
    IF held IS NOT NULL THEN
        RAISE EXCEPTION 'migration 256: members still hold the Analyst or Viewer role: %. Give each the admin or member role (PUT /api/v1/organizations/:id/members/:userId/role), then re-run', held;
    END IF;

    SELECT string_agg(DISTINCT r.organization_id::text, ', ')
      INTO homeless
      FROM api_keys k
      JOIN organization_roles r ON r.id = k.role_id
     WHERE r.is_builtin AND r.slug IN ('analyst', 'viewer')
       AND NOT EXISTS (SELECT 1 FROM organization_roles m
                        WHERE m.organization_id = r.organization_id AND m.slug = 'member' AND m.is_builtin);
    IF homeless IS NOT NULL THEN
        RAISE EXCEPTION 'migration 256: API keys sit on an Analyst or Viewer role in teams with no built-in Member role to move them to: %', homeless;
    END IF;
END
$$;

UPDATE api_keys k
   SET role_id = m.id
  FROM organization_roles r
  JOIN organization_roles m
    ON m.organization_id = r.organization_id AND m.slug = 'member' AND m.is_builtin
 WHERE k.role_id = r.id
   AND r.is_builtin AND r.slug IN ('analyst', 'viewer');

DELETE FROM organization_roles
 WHERE is_builtin AND slug IN ('analyst', 'viewer');
