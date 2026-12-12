-- 302_drop_site_install_links.sql: drop site_install_links (migration 293), the table behind the private link to a
-- site's install page. The links are removed: step 3 of section 5 of
-- an internal note (at the workspace root).
--
-- The routes, service and store that read and wrote it went in pulse-backend#1483, deployed BEFORE this migration
-- (code first, then the drop: the #264 order), so no running pod names the table when it goes. Measured before the
-- drop (06-12-2026 23:26 UTC, read only): 0 rows in production, 80 kB of empty table and indexes; no dependent view,
-- no non-internal trigger, no inbound foreign key, and in no publication. pulse_staging had not run 293 yet (its
-- newest migration was 291), so a staging start runs 293 and then this file. The table's one outbound foreign key,
-- site_id → sites ON DELETE CASCADE, goes with it. Its sealed tokens (token_enc) were under ENCRYPTION_KEY, which
-- report links use too, so no key retires with the table.
--
-- 🔴 LOCK. Dropping the REFERENCING side of a foreign key to `sites` takes an ACCESS EXCLUSIVE lock on `sites` to
-- remove the constraint's triggers there (migration 253's note: on 06-10-2026 such a DROP behind a long reader held
-- `sites` for 103 s and every request touching a site queued behind it). lock_timeout bounds that wait: if any session
-- holds a lock on sites (a long read included) the migration gives up after 5 s, its transaction (cmd/migrate wraps
-- each file in one) rolls back with nothing dropped, and the deploy fails visibly to be retried at a quieter moment,
-- never a queue on sites. TestMigration302GivesUpOnABusySitesTable holds a lock on sites and proves it.
--
-- ROLLBACK: rollback/302_rollback_drop_site_install_links.sql recreates the EMPTY table as 293 created it. Nothing
-- reads it; bringing the links back is a revert of pulse-backend#1483 (and of pulse#1222 for the page), not that file.
SET LOCAL lock_timeout = '5s';

DROP TABLE IF EXISTS site_install_links;
