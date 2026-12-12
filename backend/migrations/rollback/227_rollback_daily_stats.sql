-- Rollback for 227_drop_daily_stats.sql. Recreates the EMPTY table with the definition it had
-- when it was dropped (pg_dump --schema-only of a migration-built schema, 06-10-2026; equal to
-- production's columns, defaults and indexes). The rows are not recoverable from here: restore
-- them from a pre-drop backup or the frozen CSV in the D3 record. Nothing in the code reads the
-- table, so recreating it changes no behaviour.
CREATE TABLE IF NOT EXISTS daily_stats (
    id uuid DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
    site_id uuid NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    date date NOT NULL,
    pageviews integer DEFAULT 0,
    visitors integer DEFAULT 0,
    created_at timestamp with time zone DEFAULT now(),
    bounce_rate double precision DEFAULT 0,
    avg_duration double precision DEFAULT 0,
    avg_scroll_depth double precision DEFAULT 0,
    avg_visible_duration double precision DEFAULT 0,
    visits integer,
    CONSTRAINT daily_stats_site_id_date_key UNIQUE (site_id, date)
);
CREATE INDEX IF NOT EXISTS idx_daily_stats_date ON daily_stats (date);
CREATE INDEX IF NOT EXISTS idx_daily_stats_site_date ON daily_stats (site_id, date);
CREATE INDEX IF NOT EXISTS idx_daily_stats_site_id ON daily_stats (site_id);
