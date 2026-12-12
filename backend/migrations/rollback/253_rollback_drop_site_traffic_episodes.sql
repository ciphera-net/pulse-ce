-- Rollback for 253_drop_site_traffic_episodes.sql. Recreates the EMPTY site_traffic_episodes with the
-- definition migration 185 gave it, which equals production's (pg_dump --schema-only of the live table,
-- 06-11-2026: columns, defaults, the direction check, the primary key, both indexes and the foreign key
-- to sites). It held no rows when 253 dropped it, so recreating it empty restores everything it had.
-- Its grants come from the schema's default privileges, as they did for 185. Nothing in the code reads
-- or writes it: bringing the traffic watcher back is a revert of pulse-backend#1241 (which also needs
-- TRAFFIC_WATCH_NOT_BEFORE and CH_READ_TRAFFIC_BASELINE set again), not this file.
--
-- USAGE (manual, never applied by cmd/migrate):
--   psql -d your_database -f migrations/rollback/253_rollback_drop_site_traffic_episodes.sql
SET lock_timeout = '5s';

BEGIN;

CREATE TABLE IF NOT EXISTS site_traffic_episodes (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id    UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    direction  TEXT NOT NULL CHECK (direction IN ('fell', 'rose')),
    first_day  DATE NOT NULL,
    observed   DOUBLE PRECISION NOT NULL,
    expected   DOUBLE PRECISION NOT NULL,
    opened_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    ended_at   TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_site_traffic_episodes_site_day
    ON site_traffic_episodes(site_id, first_day DESC);
CREATE UNIQUE INDEX IF NOT EXISTS uq_site_traffic_episodes_open
    ON site_traffic_episodes(site_id, direction) WHERE ended_at IS NULL;

COMMENT ON TABLE site_traffic_episodes IS
    'One row per traffic-change episode: direction = fell|rose, first_day = the first CLOSED site-local day the condition held, ended_at = the first pass that found the site steady again (NULL while it holds). Written by internal/trafficwatch; the notification dedup key is (site_id, direction, first_day). The backtest measured 8 firing days across 4 real events, which is why this table exists.';

COMMIT;
