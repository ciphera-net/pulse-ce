-- Rollback for 230_drop_visitors_rollups.sql. Recreates the EMPTY visit_rollup,
-- visitor_month_presence and visitor_presence_days with the definitions they had when they were
-- dropped (pg_dump --schema-only of a migration-built schema, 10-10-2026; equal to production's
-- columns, defaults, constraints and indexes, read on the standby the same day). The rows are not
-- recoverable from here: restore them from a pre-drop backup. Nor are the 'visits' rollup_state
-- rows, which no registered writer reads. Nothing in the code reads or writes these tables, so
-- recreating them changes no behaviour; bringing the visits rollup writer back is a revert of the
-- code PR, not this file.
--
-- USAGE (manual, never applied by cmd/migrate):
--   psql -d your_database -f migrations/rollback/230_rollback_drop_visitors_rollups.sql
SET lock_timeout = '5s';

BEGIN;

CREATE TABLE IF NOT EXISTS visit_rollup (
    site_id             uuid NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    date                date NOT NULL,
    session_id          text NOT NULL,
    visit_no            integer NOT NULL,
    vkey                text NOT NULL,
    vmonth              text NOT NULL,
    started_at          timestamp with time zone NOT NULL,
    ended_at            timestamp with time zone NOT NULL,
    pageviews           integer DEFAULT 0 NOT NULL,
    events              integer DEFAULT 0 NOT NULL,
    duration            double precision,
    has_duration_signal boolean DEFAULT false NOT NULL,
    entry_path          text,
    exit_path           text,
    referrer            text,
    country             text,
    region              text,
    city                text,
    device_type         text,
    browser             text,
    os                  text,
    language            text,
    screen_resolution   text,
    timezone            text,
    computed_at         timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT visit_rollup_pkey PRIMARY KEY (site_id, date, session_id, visit_no)
);
CREATE INDEX IF NOT EXISTS idx_visit_rollup_vkey ON visit_rollup (site_id, vkey, date);
CREATE INDEX IF NOT EXISTS idx_visit_rollup_site_date_vkey ON visit_rollup (site_id, date, vkey);

CREATE TABLE IF NOT EXISTS visitor_month_presence (
    site_id     uuid NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    vmonth      text NOT NULL,
    vkey        text NOT NULL,
    active_days integer DEFAULT 0 NOT NULL,
    CONSTRAINT visitor_month_presence_pkey PRIMARY KEY (site_id, vmonth, vkey)
);
CREATE INDEX IF NOT EXISTS idx_visitor_month_presence_count
    ON visitor_month_presence (site_id, vmonth) INCLUDE (active_days);
CREATE INDEX IF NOT EXISTS idx_visitor_month_presence_zero
    ON visitor_month_presence (site_id, vmonth) WHERE active_days = 0;

CREATE TABLE IF NOT EXISTS visitor_presence_days (
    site_id uuid NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    date    date NOT NULL,
    CONSTRAINT visitor_presence_days_pkey PRIMARY KEY (site_id, date)
);

COMMIT;
