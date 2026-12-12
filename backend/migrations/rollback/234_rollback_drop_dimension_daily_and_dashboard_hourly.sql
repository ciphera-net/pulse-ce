-- Rollback of 234_drop_dimension_daily_and_dashboard_hourly.sql: recreates the two EMPTY tables with
-- the definitions migrations 207, 211 and 213 gave them (equal to production's, read on the standby
-- 11-10-2026). The rows come back only from a pre-drop backup; no code reads or writes these tables
-- any more, so recreating them changes no behaviour.
SET LOCAL lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS dimension_daily (
    site_id uuid NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    date date NOT NULL,
    dimension text NOT NULL,
    parent text DEFAULT ''::text NOT NULL,
    value text NOT NULL,
    pageviews bigint DEFAULT 0 NOT NULL,
    visits bigint DEFAULT 0 NOT NULL,
    bounce_visits bigint DEFAULT 0 NOT NULL,
    duration_sum double precision DEFAULT 0 NOT NULL,
    duration_measured_visits bigint DEFAULT 0 NOT NULL,
    visitors_day bigint DEFAULT 0 NOT NULL,
    visitors_hll hll,
    computed_at timestamp with time zone DEFAULT now() NOT NULL,
    page_time_sum double precision,
    page_time_count bigint,
    scroll_depth_sum double precision,
    scroll_depth_count bigint,
    PRIMARY KEY (site_id, date, dimension, parent, value)
);
CREATE INDEX IF NOT EXISTS idx_dimension_daily_site_dim_date ON dimension_daily (site_id, dimension, date);
CREATE INDEX IF NOT EXISTS idx_dimension_daily_site_dim_value_date ON dimension_daily (site_id, dimension, value, date)
    WHERE dimension = ANY (ARRAY['page'::text, 'entry_page'::text, 'exit_page'::text]);

CREATE TABLE IF NOT EXISTS dashboard_hourly (
    site_id uuid NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    date date NOT NULL,
    hour smallint NOT NULL,
    pageviews bigint DEFAULT 0 NOT NULL,
    visits bigint DEFAULT 0 NOT NULL,
    bounce_visits bigint DEFAULT 0 NOT NULL,
    duration_sum double precision DEFAULT 0 NOT NULL,
    duration_measured_visits bigint DEFAULT 0 NOT NULL,
    visitors bigint DEFAULT 0 NOT NULL,
    computed_at timestamp with time zone DEFAULT now() NOT NULL,
    scroll_sum double precision,
    scroll_count bigint,
    visible_sum double precision,
    visible_count bigint,
    PRIMARY KEY (site_id, date, hour)
);
