-- 253_drop_site_traffic_episodes.sql: drop site_traffic_episodes (migration 185), the traffic watcher's
-- episode ledger. Step 6 of an internal note (at the
-- workspace root).
--
-- The watcher that wrote and read it went in pulse-backend#1241, deployed BEFORE this migration (code
-- first, then the drop: the #264 order), so no running pod names the table when it goes. Measured
-- before the drop (06-11-2026 04:22 UTC, read only): 0 rows in production and in staging, 32 kB of
-- empty table and indexes; no dependent view, no non-internal trigger, no inbound foreign key, and in
-- no publication. Its one outbound foreign key, site_id → sites ON DELETE CASCADE, goes with it.
--
-- 🔴 LOCK. Dropping the REFERENCING side of a foreign key to `sites` takes an ACCESS EXCLUSIVE lock on
-- `sites` to remove the constraint's triggers there (migration 230's note: on 06-10-2026 such a DROP
-- behind a long reader held `sites` for 103 s and every request touching a site queued behind it).
-- lock_timeout bounds that wait: if any session holds a lock on sites (a long read included) the
-- migration gives up after 5 s, its transaction (cmd/migrate wraps each file in one) rolls back with
-- nothing dropped, and the deploy fails visibly to be retried at a quieter moment, never a queue on
-- sites. TestMigration253GivesUpOnABusySitesTable holds a lock on sites and proves it.
--
-- ROLLBACK: rollback/253_rollback_drop_site_traffic_episodes.sql recreates the EMPTY table as 185
-- created it. Nothing reads it; bringing the watcher back is a revert of #1241, not that file.
SET LOCAL lock_timeout = '5s';

DROP TABLE IF EXISTS site_traffic_episodes;
