-- Rollback of 233_drop_page_daily.sql: recreates the EMPTY Postgres page_daily with the definition
-- migration 186 gave it (equal to production's, read on the standby 11-10-2026). The rows come back
-- only from a pre-drop backup, or by copying pulse.page_daily out of ClickHouse; no code reads or
-- writes this table any more, so recreating it changes no behaviour.
SET LOCAL lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS page_daily (
    site_id    UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    date       DATE NOT NULL,
    path       TEXT NOT NULL,
    pageviews  INTEGER NOT NULL DEFAULT 0,
    visitors   INTEGER NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (site_id, date, path)
);

CREATE INDEX IF NOT EXISTS idx_page_daily_site_path_date
    ON page_daily(site_id, path, date DESC);
