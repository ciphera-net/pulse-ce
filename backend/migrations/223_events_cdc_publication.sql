-- 223_events_cdc_publication.sql — PULSE-236: the logical-replication publication that feeds
-- the ClickHouse analytics mirror (cmd/pulse-cdc, internal/cdc). Postgres stays the source of
-- truth for every write path; this publication is read-only plumbing for a consumer.
--
-- `publish_via_partition_root = true` is load-bearing, not cosmetic. `events` is RANGE
-- partitioned by month (migration 037/063): without this option a subscriber sees changes
-- tagged with the PARTITION's relation (events_y2026m10, …), so a new monthly partition is
-- invisible to an existing subscription until something re-adds it by name. With the option,
-- every change is published under the PARENT relation `events`, so create_monthly_partition()
-- (migration 063) creating next month's partition requires no publication change at all — the
-- CDC consumer's relation cache already knows "events" and keeps working across the boundary
-- unattended. This is the one subscription-shape decision that has to be right from the start;
-- getting it wrong is invisible until the month rolls over.
--
-- REPLICA IDENTITY is left at its default (the primary key, (id, timestamp)) — `events` has no
-- ALTER TABLE REPLICA IDENTITY anywhere in this migration history, so DELETE and the
-- unchanged-column half of UPDATE already carry only the PK downstream. The CDC consumer is
-- written to cope with that (site_id is looked up from its own mirror for a DELETE tombstone,
-- and the unchanged-TOAST marker for a large column fills from the mirror's current value) —
-- see internal/cdc/pipeline.go. Moving to REPLICA IDENTITY FULL would double the WAL volume of
-- every UPDATE on the hottest table in the estate to make that lookup unnecessary; not a trade
-- worth taking for a problem the consumer already solves without it.
--
-- No logical replication SLOT is created here. A slot is physical server state tied to one
-- consumer's progress (cmd/pulse-cdc creates and owns `pulse_events_ch` itself, via the
-- replication protocol, the first time it runs) — a migration is the wrong place for state a
-- consumer process, not the schema, is responsible for advancing and could leave orphaned if
-- the consumer never comes up. Publications are schema; slots are consumer lifecycle.
--
-- Idempotent: CREATE PUBLICATION has no IF NOT EXISTS before Postgres 18 production is on 16,
-- so this guards with pg_publication the same way earlier migrations guard DO $$ blocks against
-- pg_class/pg_index.
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_publication WHERE pubname = 'pulse_events_cdc') THEN
        CREATE PUBLICATION pulse_events_cdc FOR TABLE events WITH (publish_via_partition_root = true);
    END IF;
END;
$$;
