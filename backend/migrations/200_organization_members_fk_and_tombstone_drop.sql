-- 200: the foreign key replaces the tombstone (PULSE-94 Phase 7, 28-09-2026).
--
-- Design: an internal note §7 Phase 7
-- (context: §9's "the tombstone goes away" risk, §12's 28-09-2026 log entry).
-- Phase 5 made `organizations` the record instead of a mirror; this is the
-- migration that was deliberately DEFERRED off that release (build spec
-- §6.2: "the FK moves to a follow-up release after the flip"), because under
-- TEAM_WRITES=id a member row from ciphera-id's push could land before the
-- Phase 1 poller had copied that team's own row, and the FK would have
-- refused it. TEAM_WRITES=pulse has been live in production since Phase 5;
-- ciphera-id's push is refused (TEAM_WRITES_MOVED) and Phase 7 deletes that
-- caller entirely, so the race this deferral guarded against cannot happen
-- any more.
--
-- WHAT THIS BUYS. `deleted_organizations` (migration 162) existed to close a
-- resurrection race: EnsureMembership's self-heal (and the two other writers
-- that copied its guard) could re-create a member row for a team mid-delete
-- from a still-valid session JWT. Phase 7 deletes every one of those
-- self-heal writers — there is nothing left in this codebase that can insert
-- a member row for a team it was not just told exists. What remains is a
-- correctness question, not a race: a member row must never survive its
-- team's deletion. `ON DELETE CASCADE` is that guarantee, enforced by
-- Postgres rather than by every writer remembering to check a second table,
-- and DeleteTeamCascade (internal/api/team_delete.go) now deletes the
-- `organizations` row as its LAST statement specifically so this cascade is
-- what actually removes any member/role/invite-link row still standing —
-- belt-and-suspenders behind the explicit per-table deletes it already runs.
--
-- organization_invite_links already carries this FK (migration 198, table is
-- new since Phase 5) — nothing to add there. organization_roles never had
-- one; it gets the same shape as organization_members.
--
-- PRE-FLIGHT. The ADD CONSTRAINT below validates every existing row on its
-- own (Postgres refuses to add a validated FK over an orphan), but the RAISE
-- EXCEPTION block names WHICH rows would fail it and why, rather than
-- surfacing a bare "violates foreign key constraint" with no organization_id
-- to go look at.
--
-- FAST: 12 organization_members rows, 3 roles per team, in production
-- (26-09-2026 census) — nowhere near large enough to need a NOT VALID +
-- VALIDATE split.
--
-- ROLLBACK. rollback/200_organization_members_fk_and_tombstone_drop.sql drops
-- both foreign keys and re-creates `deleted_organizations` empty. It cannot
-- restore the rows that table held (Phase 7's own pre-flight requires every
-- one to already be zero before this ships) or the self-heal writers Phase 7
-- deletes in the same release — the rollback is redeploying the previous
-- image alongside it, per §7 Phase 7's own rollback note.

SET lock_timeout = '5s';

DO $$
DECLARE
    orphan_members TEXT;
    orphan_roles   TEXT;
BEGIN
    SELECT string_agg(DISTINCT m.organization_id::text, ', ')
      INTO orphan_members
      FROM organization_members m
     WHERE NOT EXISTS (SELECT 1 FROM organizations o WHERE o.id = m.organization_id);
    IF orphan_members IS NOT NULL THEN
        RAISE EXCEPTION 'organization_members holds rows for organizations with no row in organizations (%): back them by a row or delete them, then re-run migration 200', orphan_members;
    END IF;

    SELECT string_agg(DISTINCT r.organization_id::text, ', ')
      INTO orphan_roles
      FROM organization_roles r
     WHERE NOT EXISTS (SELECT 1 FROM organizations o WHERE o.id = r.organization_id);
    IF orphan_roles IS NOT NULL THEN
        RAISE EXCEPTION 'organization_roles holds rows for organizations with no row in organizations (%): back them by a row or delete them, then re-run migration 200', orphan_roles;
    END IF;
END
$$;

ALTER TABLE organization_members
    ADD CONSTRAINT fk_organization_members_organization
    FOREIGN KEY (organization_id) REFERENCES organizations(id) ON DELETE CASCADE;

ALTER TABLE organization_roles
    ADD CONSTRAINT fk_organization_roles_organization
    FOREIGN KEY (organization_id) REFERENCES organizations(id) ON DELETE CASCADE;

DROP TABLE IF EXISTS deleted_organizations;

COMMENT ON CONSTRAINT fk_organization_members_organization ON organization_members IS
    'PULSE-94 Phase 7: replaces deleted_organizations as the tombstone. A member row cannot outlive its team.';

COMMENT ON CONSTRAINT fk_organization_roles_organization ON organization_roles IS
    'PULSE-94 Phase 7: same guarantee as fk_organization_members_organization, for role rows.';
