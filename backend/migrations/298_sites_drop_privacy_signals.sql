-- 298_sites_drop_privacy_signals.sql: sites drops respect_dnt and respect_gpc (05-12-2026).
--
-- The per-site Do Not Track and Global Privacy Control switches (migration 205, PULSE-164) are retired: every site
-- leaves out browsers that send Do Not Track and counts those that send Global Privacy Control, and no setting changes
-- that (record an internal note). Since pulse-backend#1474 no code reads or writes the
-- two columns, and the script-settings answer serves both keys from code: code first, then this migration (the order
-- the #264 cleanup contract set).
--
-- LOCK: DROP COLUMN is a catalog change (no rewrite) under ACCESS EXCLUSIVE on a small table, bounded below.
--
-- ROLLBACK: rollback/298_rollback_sites_drop_privacy_signals.sql (the binary reverted first). It restores both columns
-- with migration 205's type and default; the values the sites held are not kept, and nothing reads them any more.

SET LOCAL lock_timeout = '5s';

ALTER TABLE IF EXISTS sites
    DROP COLUMN IF EXISTS respect_dnt,
    DROP COLUMN IF EXISTS respect_gpc;
