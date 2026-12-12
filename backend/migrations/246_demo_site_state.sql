-- 246_demo_site_state.sql — the demo-site generator's state and its backfill cursor (PUL-34 PR 3b,
-- an internal note §5 and §6; the census entry is worker G6).
--
-- WHAT IT IS. One row per demo site (in practice one: the site sites.is_demo marks): where the generator
-- (internal/demosite's worker, behind DEMO_SITE_GENERATOR=on) has got to, so that a pod that takes over the
-- worker's lock, or a rollout in the middle of a backfill, resumes from THIS ROW and never from its memory.
-- Provisioning (cmd/demo-site-provision) writes it in state 'backfill'; only the worker advances it. No row
-- (or no demo site) is the worker's idle state: nothing is generated.
--
--   state               'backfill' while closed site-local days are written in waves, 'live' once the history
--                       is complete and the 30 s tail runs.
--   history_start_day   the first backfilled site-local day, fixed at provisioning and never changed (provisioning
--                       sets sites.first_event_at to the same day). It is the model's anchor (the growth curve
--                       is measured from it), so a later run of any day draws the values the first run drew: a
--                       rolling "393 days ago" would move every day's draw by one and ADD rows beside the old ones.
--   backfill_next_day   the site-local day the backfill writes next; every day from history_start_day up to it is
--                       written and servable. NULL once live.
--   live_written_until  the instant up to which the live tail has written events (it writes (this, now]); NULL
--                       while backfilling.
--   daily_rows_day      the last site-local day whose once-a-day rows (performance check, capture, closed-day
--                       journeys, trimming to the horizon) are done; NULL before the first.
--   model_version       the version of the generator's model the rows were written under, so that the worker can
--                       refuse to write a day under another one: a changed model re-draws keys, and a re-run
--                       would then add rows beside the old ones instead of replacing them.
--   last_tick_at        the instant of the last COMPLETED tick, a wave or a live tick; NULL before the first.
--
-- The CHECKs make an impossible state unrepresentable instead of leaving it to the worker's care: a
-- backfilling row has a cursor and no live position, a live row the reverse, and the cursor never sits before
-- the history it counts from. The change from 'backfill' to 'live' is ONE UPDATE that sets both.
--
-- NO FOREIGN KEY to sites, on purpose, as in 237: creating one takes SHARE ROW EXCLUSIVE on sites, which waits
-- for every open write to sites and queues every new one behind the wait. The worker reads the site by
-- sites.is_demo; a row left behind by a deleted demo site is a few bytes and harmless.
--
-- LOCK: a new table with no foreign key. CREATE TABLE IF NOT EXISTS takes no lock on any other table, and a
-- re-run takes none at all: the comment is guarded on obj_description, since COMMENT ON locks the table even
-- when it changes nothing (TestMigration246TakesNoLockWhenAlreadyApplied, as 237's).
--
-- OWNER: the migrating role (pulse_owner in production, pulse_staging_owner on staging). pulse-backend's
-- runtime credential (IN ROLE pulse_app) gets SELECT/INSERT/UPDATE/DELETE from pulse_owner's default
-- privileges on public tables, which is all the worker needs: migration 237 recorded that default ACL as
-- measured on production 11-10-2026 (pulse_owner|public|r|pulse_app=arwd), and no migration grants to
-- pulse_app by hand. Only the server reads this table, so no restricted login needs a grant file in Infra.
-- CI migrates as a superuser with no such roles, so a wrong owner or a missing default privilege cannot show
-- there: re-measure pg_default_acl on production before the worker is switched on.
--
-- ROLLBACK: rollback/246_rollback_demo_site_state.sql drops the table, only with DEMO_SITE_GENERATOR off (or
-- the binary reverted): the worker reads and writes it on every tick.

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS demo_site_state (
    site_id            UUID        PRIMARY KEY,
    state              TEXT        NOT NULL CHECK (state IN ('backfill', 'live')),
    history_start_day  DATE        NOT NULL,
    backfill_next_day  DATE,
    live_written_until TIMESTAMPTZ,
    daily_rows_day     DATE,
    model_version      INTEGER     NOT NULL CHECK (model_version > 0),
    last_tick_at       TIMESTAMPTZ,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT demo_site_state_cursor_matches_state
        CHECK ((state = 'backfill') = (backfill_next_day IS NOT NULL)),
    CONSTRAINT demo_site_state_live_position_matches_state
        CHECK ((state = 'live') = (live_written_until IS NOT NULL)),
    CONSTRAINT demo_site_state_cursor_not_before_history
        CHECK (backfill_next_day IS NULL OR backfill_next_day >= history_start_day)
);

DO $$
BEGIN
    IF obj_description('public.demo_site_state'::regclass, 'pg_class') IS NULL THEN
        COMMENT ON TABLE demo_site_state IS
            'The demo-site generator''s state and backfill cursor (PUL-34): one row per demo site, written by provisioning and advanced only by the generator worker, which resumes from it after a rollout or a lock move. state is backfill (cursor backfill_next_day) or live (position live_written_until); history_start_day anchors the model so a re-run draws the same rows. No foreign key to sites, as ingest_accepted_daily.';
    END IF;
END;
$$;
