-- Rollback of 242_drop_dashboard_daily.sql: recreates the EMPTY table with the definition migrations
-- 207 and 211 gave it (equal to production's, read on the standby 11-10-2026). The rows come back
-- only from a pre-drop backup, and the 'dashboard' kind's rollup_state rows are not recreated: no
-- code reads or writes this table any more, and no writer is registered for that kind, so
-- recreating it changes no behaviour.
SET LOCAL lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS dashboard_daily (
    site_id uuid NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    date date NOT NULL,
    pageviews bigint DEFAULT 0 NOT NULL,
    visits bigint DEFAULT 0 NOT NULL,
    bounce_visits bigint DEFAULT 0 NOT NULL,
    duration_sum double precision DEFAULT 0 NOT NULL,
    duration_measured_visits bigint DEFAULT 0 NOT NULL,
    scroll_sum double precision DEFAULT 0 NOT NULL,
    scroll_count bigint DEFAULT 0 NOT NULL,
    scroll_25 bigint DEFAULT 0 NOT NULL,
    scroll_50 bigint DEFAULT 0 NOT NULL,
    scroll_75 bigint DEFAULT 0 NOT NULL,
    scroll_100 bigint DEFAULT 0 NOT NULL,
    scroll_total bigint DEFAULT 0 NOT NULL,
    visible_sum double precision DEFAULT 0 NOT NULL,
    visible_count bigint DEFAULT 0 NOT NULL,
    visitors_day bigint DEFAULT 0 NOT NULL,
    visitors_hll hll,
    computed_at timestamp with time zone DEFAULT now() NOT NULL,
    PRIMARY KEY (site_id, date)
);
