-- PageSpeed -> Performance: durable identifiers (phase 3, EXPAND half).
--
-- WHY THE RENAME. "PageSpeed" is Google's product name — PageSpeed Insights —
-- and this instrument stopped calling Google's API at the 14-08-2026 cutover to
-- a self-hosted Lighthouse. It also named one of the FOUR categories it reports
-- (performance, accessibility, best practices, SEO); three of those are not
-- speed.
--
-- 🔴 THIS MIGRATION MUST NOT BREAK THE OLD POD. Migrations run in the NEW pod's
-- initContainer while the OLD pod is still serving (RollingUpdate,
-- maxUnavailable 0) — the same constraint migration 139 was written around. A
-- bare table rename would 500 every read the old pod makes for the length of the
-- rollout. So this is the EXPAND half only:
--
--   * the tables are renamed, and COMPATIBILITY VIEWS keep the old names working
--   * the permission is ADDED, not replaced, so both names authorise
--   * the notification event types are left ALONE entirely (see below)
--
-- The CONTRACT half — dropping the views and the old permission string — belongs
-- in a later migration, after the release that reads only the new names is out.
--
-- ⚠️ NUMBERING NOTE. `14-08-2026-pagespeed-instrument-rebuild-as-built.md` says
-- "migration 140 drops both defaults ... in the same release that drops
-- pagespeed_config.url". THAT MIGRATION WAS NEVER WRITTEN — verified against
-- production on 15-08-2026: pagespeed_config.url still exists, and
-- pagespeed_checks.source still defaults to 'psi' with status defaulting to 'ok'.
-- So a forgotten source column still silently claims PSI provenance, which is
-- exactly what that contract step existed to stop. It is still owed and is now a
-- LATER number, not this one. Recorded so taking 140 for something else does not
-- quietly bury it.

SET lock_timeout = '5s';

-- ---------------------------------------------------------------------------
-- Tables. RENAME keeps indexes, constraints and defaults attached (their own
-- names stay 'pagespeed_*', which is cosmetic and not worth a second rewrite).
-- ---------------------------------------------------------------------------
ALTER TABLE pagespeed_checks RENAME TO performance_checks;
ALTER TABLE pagespeed_config RENAME TO performance_config;

-- A single-table `SELECT *` view is AUTO-UPDATABLE in Postgres, so the old pod's
-- INSERT/UPDATE/SELECT all keep working through these unchanged, including the
-- base table's column defaults and RETURNING. Verified against a real database
-- before shipping rather than assumed — see the migration's test.
CREATE VIEW pagespeed_checks AS SELECT * FROM performance_checks;
CREATE VIEW pagespeed_config AS SELECT * FROM performance_config;

COMMENT ON VIEW pagespeed_checks IS
  'Compatibility shim for the PageSpeed->Performance rename (migration 140). Drop once no deployed pod reads the old name.';
COMMENT ON VIEW pagespeed_config IS
  'Compatibility shim for the PageSpeed->Performance rename (migration 140). Drop once no deployed pod reads the old name.';

-- ---------------------------------------------------------------------------
-- Permission. organization_roles.permissions is a TEXT[], and 18 rows carried
-- 'pagespeed.manage' when this was written.
--
-- ADDITIVE ON PURPOSE. Replacing the string would revoke the capability from
-- every one of those roles for the length of the rollout, because the OLD pod
-- authorises on 'pagespeed.manage' and would no longer find it. Both names
-- authorise until the contract migration removes the old one.
-- ---------------------------------------------------------------------------
UPDATE organization_roles
   SET permissions = array_append(permissions, 'performance.manage')
 WHERE 'pagespeed.manage' = ANY (permissions)
   AND NOT ('performance.manage' = ANY (permissions));

-- ---------------------------------------------------------------------------
-- Notification event types are NOT touched.
--
-- notification_events.type is a historical record of what was sent. Rewriting
-- 'site_pagespeed_drop' rows would edit the past, and the renderer has to keep
-- understanding the old string anyway for anything already delivered. New events
-- use the new type; the renderer accepts both. Nothing to migrate.
-- ---------------------------------------------------------------------------
