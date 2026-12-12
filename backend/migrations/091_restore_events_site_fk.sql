-- 091_restore_events_site_fk.sql
--
-- Restores the events.site_id → sites(id) ON DELETE CASCADE foreign key
-- that was originally defined in migration 001 but lost when migration 037
-- recreated the events table as a partitioned table without re-declaring
-- the constraint.
--
-- Discovered 13-04-2026 during the B.1 account-deletion end-to-end test:
-- after deleting two test workspaces, 400 events remained orphaned in the
-- partitioned events table because the cascade never fired.
--
-- This migration:
--   1. Cleans up any pre-existing orphan events (events whose site no
--      longer exists). Without this step, ADD CONSTRAINT would fail with
--      a foreign-key violation on the orphans.
--   2. Adds the FK back. Because events is partitioned (RANGE on
--      timestamp), the FK is applied to the partitioned parent and
--      automatically propagates to every existing and future partition.
--      Requires PostgreSQL 12+ (we're on 16).

DELETE FROM events WHERE site_id NOT IN (SELECT id FROM sites);

ALTER TABLE events
    ADD CONSTRAINT events_site_id_fkey
    FOREIGN KEY (site_id) REFERENCES sites(id) ON DELETE CASCADE;
