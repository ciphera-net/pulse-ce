-- 242_drop_dashboard_daily.sql: drop the last of the three retired dashboard rollups, dashboard_daily
-- (migration 207, its scroll and visible columns from 211), and the retired 'dashboard' kind's
-- rollup_state rows (PUL-17, Phase 2 of
-- an internal note).
--
-- Its last reader was the traffic baseline (database.BaselineHistory: the traffic watcher and the
-- site traffic status endpoint), which reads ClickHouse since CH_READ_TRAFFIC_BASELINE was turned on;
-- the code PR that deployed BEFORE this migration removed every read and write of the table: the
-- baseline's Postgres leaf (now database.ErrTrafficBaselineNotOnPostgres, and cmd/server refuses to
-- boot with ClickHouse configured and that surface not on), the 'dashboard' rollup kind's writer and
-- its rollup_src ClickHouse arm (CH_READ_DASHBOARD_ROLLUP), and the table's place in the analytics
-- reset (code first, then the drop: the #264 order). No running pod names it when it goes.
--
-- 🔴 MERGE ONLY AFTER THE BASELINE'S CLICKHOUSE ARM IS DEPLOYED, ITS FLAG ON AND VERIFIED. The
-- previous image's rollup writer writes dashboard_daily every minute; on 11-10-2026 migration 234's
-- DROP deadlocked with exactly such a writer (it takes ACCESS EXCLUSIVE on sites too) and the
-- migrate init crash-looped until the old pods were gone. With the code PR deployed first, the image
-- this migration ships in is the first that writes nothing to the table, and the pods it replaces
-- read it only through a flag already turned to ClickHouse.
--
-- Measured on production before the drop (11-10-2026, standby, read only): dashboard_daily 1,648 kB
-- / 2,986 rows; rollup_state holds 2,986 'dashboard' rows (1 dirty) beside 2,986 'funnels' rows,
-- which STAY (the kind is still registered). Owned by pulse_owner, as is `sites`; the production
-- migrate role is a member of pulse_owner with INHERIT, so it may drop it (the ownership check CI
-- cannot see, CI migrating as the database owner). No dependent view or rule, no trigger, no inbound
-- foreign key, not in the CDC publication. One outbound foreign key, site_id → sites ON DELETE
-- CASCADE, which goes with the table.
--
-- 🔴 LOCK. Dropping the REFERENCING side of a foreign key to `sites` takes an ACCESS EXCLUSIVE lock
-- on `sites` to remove the constraint's triggers there; on 06-10-2026 a DROP behind a long reader
-- held `sites` for 103 s and every request touching a site queued behind it. lock_timeout bounds
-- that wait: if any session holds a lock on sites (a long read included) the migration gives up
-- after 5 s, its transaction (cmd/migrate wraps each file in one) rolls back with nothing dropped,
-- and the deploy fails visibly to be retried at a quieter moment — never a queue on sites.
-- TestMigration242GivesUpOnABusySitesTable holds a lock on sites and proves it.
--
-- The rows are not kept: every number in them is computable from pulse.events (the traffic baseline
-- counts them there), and every pre-drop backup holds them. The production comparison of the two
-- before the drop is in the design doc's §6 (lane F). rollback/242_rollback_drop_dashboard_daily.sql
-- recreates the EMPTY table with the definition it had (equal to production's columns, defaults,
-- constraints and indexes, read on the standby 11-10-2026); nothing in the code reads it, and the
-- 'dashboard' rollup_state rows are not recreated (no writer is registered for them).
SET LOCAL lock_timeout = '5s';

DROP TABLE IF EXISTS dashboard_daily;

DELETE FROM rollup_state WHERE kind = 'dashboard';
