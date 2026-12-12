-- 235_drop_session_flows_and_path_transitions.sql: drop the retired Postgres Journeys tables —
-- session_flows and path_transitions (migration 046) — (PUL-17, Phase 2 of
-- an internal note;
-- an internal note §9, §13).
--
-- The Journeys tab reads the ClickHouse Journeys store (journey_flows, journey_transitions, the
-- journey_days pointer), its only store, and the code PR that deployed BEFORE this migration
-- removed every read and write of these two tables: the producer's dual write, the gap-fill
-- re-queue, the entry points, the Sankey's and the data window floor's Postgres arms, the retention
-- step, the reset's two deletes and the one-time copy command (code first, then the drop: the #264
-- order). No running pod names them when they go.
--
-- 🔑 journey_day_state STAYS: it is the producer's completion record (the forward aggregator's
-- resume watermark), transactional progress state like rollup_state, written with every day the
-- producer stores on ClickHouse.
--
-- Measured on production before the drop (11-10-2026, standby, read only): session_flows 1,094 MB /
-- ~1.82 M rows, path_transitions 638 MB / ~1.19 M rows. Both owned by pulse_owner, as is `sites`;
-- the production migrate role is a member of pulse_owner with INHERIT, so it may drop them (the
-- ownership check CI cannot see, CI migrating as the database owner). No dependent view or rule, no
-- trigger, no inbound foreign key, not in the CDC publication, not partitioned. Each has one
-- outbound foreign key, site_id → sites ON DELETE CASCADE, which goes with its table. ClickHouse
-- held every day these tables did (the one-time copy, 10-10-2026: 898 days copied, 900 verified
-- row for row) and has been written first by the producer since; on 11-10-2026 every live ClickHouse
-- day (911) had its journey_day_state row with the same session count.
--
-- 🔴 LOCK. Dropping the REFERENCING side of a foreign key to `sites` takes an ACCESS EXCLUSIVE lock
-- on `sites` to remove the constraint's triggers there; on 06-10-2026 a DROP behind a long reader
-- held `sites` for 103 s and every request touching a site queued behind it. lock_timeout bounds
-- that wait: if any session holds a lock on sites (a long read included) the migration gives up
-- after 5 s, its transaction (cmd/migrate wraps each file in one) rolls back with nothing dropped,
-- and the deploy fails visibly to be retried at a quieter moment — never a queue on sites. Set
-- before EACH drop, so the bound reads at the statement it governs (SET LOCAL holds for the rest of
-- the transaction either way). TestMigration235GivesUpOnABusySitesTable holds a lock on sites and
-- proves it.
--
-- The rows are not kept: every day is on ClickHouse, and every pre-drop backup holds them.
-- rollback/235_rollback_drop_session_flows_and_path_transitions.sql recreates the EMPTY tables with
-- the definitions they had (migration 046, equal to production's columns, defaults, constraints
-- and indexes, read on the standby 11-10-2026); nothing in the code reads them.
SET LOCAL lock_timeout = '5s';
DROP TABLE IF EXISTS session_flows;

SET LOCAL lock_timeout = '5s';
DROP TABLE IF EXISTS path_transitions;
