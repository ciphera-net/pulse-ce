-- 248_lifecycle_feed_state.sql — what Dittofeed was last told about each workspace (the lifecycle feed,
-- internal/jobs/lifecycle_feed_job.go; plan an internal note,
-- "Events in: the build").
--
-- The feed is level-triggered: every pass computes each workspace's traits from Pulse's own tables and
-- sends an `identify` to Dittofeed when they changed or were last sent more than a day ago. One row per
-- workspace Dittofeed has been told about: the hash of the traits it holds and when they were sent. The row
-- is the job's memory across replicas and restarts, so a quiet workspace costs one send a day, not one a
-- pass.
--
-- 🔑 NO FOREIGN KEY to organizations, on purpose: the row must OUTLIVE its workspace. A row whose workspace
-- is gone is how the next pass knows to erase that workspace in Dittofeed (DELETE /api/admin/users); the row
-- is deleted only after Dittofeed confirmed. A cascade would delete the row with the workspace and leave
-- Dittofeed holding the workspace's events for ever. (It would also lock organizations, a referenced table,
-- for no gain.)
--
-- Nothing here is about a person: a workspace id, a hash, a time.
--
-- LOCK: a new table, no foreign key: CREATE TABLE IF NOT EXISTS locks nothing else, and a re-run locks
-- nothing at all (the comment is guarded, as in 237).
--
-- OWNER: the migrating role (pulse_owner in production). pulse-backend's runtime credential (IN ROLE
-- pulse_app) gets SELECT/INSERT/UPDATE/DELETE from pulse_owner's default privileges on public tables, which
-- the upsert (INSERT … ON CONFLICT DO UPDATE) and the erasure (DELETE) need.
--
-- ROLLBACK: rollback/248_rollback_lifecycle_feed_state.sql (the binary reverted first: the feed reads and
-- writes this table every pass).

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS lifecycle_feed_state (
    organization_id UUID        PRIMARY KEY,
    traits_hash     TEXT        NOT NULL CHECK (traits_hash <> ''),
    sent_at         TIMESTAMPTZ NOT NULL
);

DO $$
BEGIN
    IF obj_description('public.lifecycle_feed_state'::regclass, 'pg_class') IS NULL THEN
        COMMENT ON TABLE lifecycle_feed_state IS
            'The lifecycle feed''s memory: the hash of the traits Dittofeed last received for each workspace, and when. No foreign key: a row whose workspace is gone drives that workspace''s erasure in Dittofeed, and is deleted once Dittofeed confirmed.';
    END IF;
END
$$;
