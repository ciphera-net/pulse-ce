-- Rollback of 246_demo_site_state.sql. Only with DEMO_SITE_GENERATOR off (or the binary reverted): the
-- generator worker reads and writes demo_site_state on every tick, and the row is its only record of how far
-- the backfill has got, so dropping the table under a running worker fails every tick.
--
-- It also drops history_start_day, the model's anchor. The rows already written stay, and a re-run of a day
-- replaces its rows only if it draws the same keys: after a rollback, provisioning must take the anchor again
-- from sites.first_event_at (the same day), or every day's draw moves and a re-run adds rows beside the old
-- ones.
SET lock_timeout = '5s';
DROP TABLE IF EXISTS demo_site_state;
