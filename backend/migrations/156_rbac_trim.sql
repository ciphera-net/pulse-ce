-- Batch 4 of the pre-launch triage: the RBAC trim's data half.
--
-- 1) Strip the seven never-checked permission strings from
--    organization_roles.permissions. Unlike migrations 152/153/155 there is no
--    strict same-release ordering constraint left: the validator that used to
--    400 role edits over unknown strings (validateRolePermissions) is deleted
--    in this same release together with role editing itself, so an orphan
--    string can no longer break anything. The strip is data honesty — stored
--    arrays should not carry capabilities the catalogue does not know. Note
--    that API keys resolve permissions LIVE: api_keys stores role_id only (no
--    permissions column) and every request resolves through the cached
--    permissions.Resolver, so this strip changes the authority of every
--    already-minted key the moment it runs — the intended effect, and harmless
--    here because none of the seven strings ever gated anything.
--    None of the seven ever gated a server-side check: reads authorise on org
--    membership; org deletion and team mutation are enforced by ciphera-id
--    (owner / owner-or-admin) and reach pulse over the internal channel.
--
-- 2) DROP organization_invitations. Zero code references (the live invite
--    feature is invite_links, a different table, owned by ciphera-id), zero
--    rows ever (measured 15-08-2026), and NO pulse-backend migration ever
--    created it — the table predates the migration series, which is why this
--    is IF EXISTS: environments built purely from migrations (CI, local) do
--    not have it. NOT RECOVERABLE BY ROLLBACK; recoverable from backup, and
--    there is nothing to recover.
--
-- IDEMPOTENT: the && predicate matches only rows still carrying at least one
-- of the seven; the rebuild preserves the order of the survivors; the DROP is
-- IF EXISTS.

SET lock_timeout = '5s';

UPDATE organization_roles
   SET permissions = COALESCE(
         (SELECT array_agg(p ORDER BY ord)
            FROM unnest(permissions) WITH ORDINALITY AS t(p, ord)
           WHERE p NOT IN ('sites.view', 'analytics.view', 'quarantine.view',
                           'team.view', 'team.invite', 'team.manage', 'org.delete')),
         '{}')
 WHERE permissions && ARRAY['sites.view', 'analytics.view', 'quarantine.view',
                            'team.view', 'team.invite', 'team.manage', 'org.delete'];

DROP TABLE IF EXISTS organization_invitations;
