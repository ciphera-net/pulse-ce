-- Rollback for 140 — put the PageSpeed names back.
--
-- 🔴 ROLL THE DEPLOYMENT BACK FIRST. Migration 140 is the EXPAND half of a rename:
-- it left the old names working so the OLD pod could keep serving while the NEW
-- one migrated. This file is the mirror image and has the mirror hazard — a pod
-- running the post-rename code reads `performance_checks` / `performance_config`
-- directly, and this file removes those names. Run it only once no pod serving
-- traffic reads them, i.e. after the Deployment is back on a pre-rename image.
--
-- ⚠️ RUN THIS BEFORE rollback/139_pagespeed_provenance.sql, NOT AFTER. While 140
-- is applied, `pagespeed_checks` is a VIEW, and 139's rollback does
-- `ALTER TABLE pagespeed_checks DROP COLUMN ...`. Postgres rejects that:
--   ERROR:  ALTER action DROP COLUMN cannot be performed on relation "pagespeed_checks"
--   DETAIL:  This operation is not supported for views.
-- Measured against a real database, not assumed. Unwinding both means 140 then
-- 139, in that order.
--
-- Nothing here loses data. The tables keep every row; only the names move back.

SET lock_timeout = '5s';

-- ---------------------------------------------------------------------------
-- Views first — each one occupies the name its base table is about to reclaim,
-- so renaming before dropping fails on a duplicate relation name.
-- ---------------------------------------------------------------------------
DROP VIEW IF EXISTS pagespeed_checks;
DROP VIEW IF EXISTS pagespeed_config;

ALTER TABLE IF EXISTS performance_checks RENAME TO pagespeed_checks;
ALTER TABLE IF EXISTS performance_config RENAME TO pagespeed_config;

-- ---------------------------------------------------------------------------
-- Permission. The forward migration APPENDED 'performance.manage' to exactly
-- those roles that already carried 'pagespeed.manage', so that pairing is what
-- identifies the rows it touched. Scoping the removal by it means a role granted
-- 'performance.manage' by some other route — a role created after the contract
-- migration, say — is left alone rather than silently stripped.
--
-- Dropping the new string is safe in either direction: pre-rename code
-- authorises on 'pagespeed.manage', which this never removes.
-- ---------------------------------------------------------------------------
UPDATE organization_roles
   SET permissions = array_remove(permissions, 'performance.manage')
 WHERE 'pagespeed.manage' = ANY (permissions)
   AND 'performance.manage' = ANY (permissions);

-- Notification event types were never touched going forward, so there is
-- nothing to restore here.

DELETE FROM schema_migrations WHERE filename = '140_performance_rename.sql';
