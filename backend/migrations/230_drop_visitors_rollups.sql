-- 230_drop_visitors_rollups.sql: drop the retired Postgres visits rollups — visit_rollup
-- (migration 208, its index from 210), visitor_month_presence and visitor_presence_days (214,
-- the zero-row index from 218) — and the retired 'visits' kind's rollup_state rows (PUL-17,
-- Phase 2 of an internal note).
--
-- The Visitors tab reads per-day state on ClickHouse (ds_visit / ds_visitor_set, CH_READ_VISITORS)
-- and the code that wrote and read these tables — the visits rollup writer, its presence
-- maintenance, its retention purge, the legacy read path and the 'visits' confirmed-day gate —
-- went in the code PR that deployed BEFORE this migration (code first, then the drop: the #264
-- order), so no running pod names them when they go. Merge only after a full day of production
-- with zero Postgres reads on the Visitors surface (the plan doc's §9 has the merge gate).
--
-- Measured on production before the drop (10-10-2026 16:15 UTC, standby, read only): visit_rollup
-- 1,392 MB / ~2.0 M rows, visitor_month_presence 367 MB / ~1.37 M, visitor_presence_days 384 kB /
-- ~3,100 — about 1.76 GB of pulse; rollup_state holds 2,971 'visits' rows (3 dirty). The three
-- tables have no dependent view, function or trigger and no inbound foreign key, and are not in
-- the CDC publication (pulse_events_cdc lists events and cerberus_session_holds). Each has one
-- outbound foreign key, site_id → sites ON DELETE CASCADE, and it goes with its table.
--
-- 🔴 LOCK. Dropping the REFERENCING side of a foreign key to `sites` takes an ACCESS EXCLUSIVE lock
-- on `sites` to remove the constraint's triggers there; on 06-10-2026 a DROP behind a long reader
-- held `sites` for 103 s and every request touching a site queued behind it. lock_timeout bounds
-- that wait: if any session holds a lock on sites (a long read included) the migration gives up
-- after 5 s, its transaction (cmd/migrate wraps each file in one) rolls back with nothing dropped,
-- and the deploy fails visibly to be retried at a quieter moment — never a queue on sites.
-- TestMigration230GivesUpOnABusySitesTable holds a lock on sites and proves it.
--
-- The rows are not kept: the data is per-person (visitor keys, paths), every pre-drop backup holds
-- it, and per-day state rebuilds the same visits from pulse.events (it is written with the
-- statement the retired writer read, database.VisitRollupDaySelectCH).
-- rollback/230_rollback_drop_visitors_rollups.sql recreates the EMPTY tables with the definitions
-- they had (pg_dump --schema-only of a migration-built schema, 10-10-2026; equal to production's
-- columns, defaults, constraints and indexes); nothing in the code reads them.
SET LOCAL lock_timeout = '5s';

DROP TABLE IF EXISTS visitor_presence_days;
DROP TABLE IF EXISTS visitor_month_presence;
DROP TABLE IF EXISTS visit_rollup;

-- The retired kind's due-list rows: the writer has read registered kinds only since the code PR
-- (aggregator.rollupKindsArg), so these have been inert since then; this removes them.
DELETE FROM rollup_state WHERE kind = 'visits';
