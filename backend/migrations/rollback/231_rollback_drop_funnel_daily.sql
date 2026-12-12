-- Rollback for 231_drop_funnel_daily.sql. Recreates the EMPTY funnel_daily with the definition it
-- had when it was dropped: migration 209's, which is what production held (columns, defaults, the
-- primary key and both ON DELETE CASCADE foreign keys, read on the standby 11-10-2026). The rows
-- are not recoverable from here: restore them from a pre-drop backup, or copy them back from
-- pulse.funnel_daily. Nothing in the code reads or writes this table, so recreating it changes no
-- behaviour; bringing the Postgres funnel_daily back is a revert of the code PR, not this file.
--
-- Run it as the owner role (pulse_owner, as cmd/migrate does): its default privileges then grant
-- pulse_app arwd and backup_ro r, the grants production's table carried (measured the same day).
--
-- USAGE (manual, never applied by cmd/migrate):
--   psql -d your_database -f migrations/rollback/231_rollback_drop_funnel_daily.sql
SET lock_timeout = '5s';

BEGIN;

CREATE TABLE IF NOT EXISTS funnel_daily (
    site_id          uuid NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    funnel_id        uuid NOT NULL REFERENCES funnels(id) ON DELETE CASCADE,
    date             date NOT NULL,
    step_no          smallint NOT NULL,
    reached          bigint DEFAULT 0 NOT NULL,
    from_prev_times  double precision[] DEFAULT '{}' NOT NULL,
    from_entry_times double precision[] DEFAULT '{}' NOT NULL,
    computed_at      timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT funnel_daily_pkey PRIMARY KEY (site_id, funnel_id, date, step_no)
);

COMMIT;
