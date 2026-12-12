-- 234_drop_dimension_daily_and_dashboard_hourly.sql: drop two of the three retired dashboard rollups —
-- dimension_daily (migration 207, its page-timing columns and index from 213) and dashboard_hourly
-- (207, its scroll/visible columns from 211) — (PUL-17, Phase 2 of
-- an internal note).
--
-- ClickHouse serves every dashboard read, and the code PR that deployed BEFORE this migration
-- removed every read and write of these two tables: the rollup arms of the Postgres per-card
-- leaves, the hour series' dashboard_hourly arm, the pages-table arm, and the 'dashboard' kind
-- writer's dimension and hourly halves (code first, then the drop: the #264 order). No running pod
-- names them when they go.
--
-- 🔑 dashboard_daily, the third, STAYS (and so do the 'dashboard' kind and its rollup_state rows):
-- the traffic watcher (internal/trafficwatch) and the site traffic status endpoint read its
-- visitors_day through database.BaselineHistory, live in production, with no ClickHouse
-- implementation yet. It goes once that reader moves.
--
-- Measured on production before the drop (11-10-2026, standby, read only): dimension_daily 1,223 MB
-- / ~2.1 M rows, dashboard_hourly 2,240 kB / 10,097 rows. Both owned by pulse_owner, as is `sites`;
-- the production migrate role is a member of pulse_owner with INHERIT, so it may drop them (the
-- ownership check CI cannot see, CI migrating as the database owner). No dependent view or rule, no
-- trigger, no inbound foreign key, not in the CDC publication. Each has one outbound foreign key,
-- site_id → sites ON DELETE CASCADE, which goes with its table.
--
-- 🔴 LOCK. Dropping the REFERENCING side of a foreign key to `sites` takes an ACCESS EXCLUSIVE lock
-- on `sites` to remove the constraint's triggers there; on 06-10-2026 a DROP behind a long reader
-- held `sites` for 103 s and every request touching a site queued behind it. lock_timeout bounds
-- that wait: if any session holds a lock on sites (a long read included) the migration gives up
-- after 5 s, its transaction (cmd/migrate wraps each file in one) rolls back with nothing dropped,
-- and the deploy fails visibly to be retried at a quieter moment — never a queue on sites.
-- TestMigration234GivesUpOnABusySitesTable holds a lock on sites and proves it.
--
-- The rows are not kept: every number in them is computable from pulse.events, and every pre-drop
-- backup holds them. rollback/234_rollback_drop_dimension_daily_and_dashboard_hourly.sql recreates
-- the EMPTY tables with the definitions they had (equal to production's columns, defaults,
-- constraints and indexes, read on the standby 11-10-2026); nothing in the code reads them.
SET LOCAL lock_timeout = '5s';

DROP TABLE IF EXISTS dimension_daily;
DROP TABLE IF EXISTS dashboard_hourly;
