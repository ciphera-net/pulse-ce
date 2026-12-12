-- 226_daystate_builder_state.sql — two small Postgres-side tables for the ClickHouse
-- per-day dashboard-state builder (PULSE-260, cmd/pulse-daystate). The state itself
-- (ds_meta/ds_total/...) lives in ClickHouse (internal/analytics/daystate/schema.sql);
-- these two live in Postgres because they are exactly the kind of thing Postgres is
-- already the source of truth for — a site's own activity, and this PROCESS's own
-- liveness — and because the builder already needs a Postgres connection anyway (site
-- timezones and retention live only in `sites`, never mirrored to ClickHouse).
--
-- daystate_site_views: "recently viewed" for the open-day-state priority tier (design
-- doc §4.1 Scheduling, §4.9 Phase 4: "a dashboard view in the last 30 min (generic by
-- recency)"). Written by the DASHBOARD READ PATH on every served dashboard request —
-- one UPSERT per (site, request), never a site list the builder is told about by name,
-- so the mechanism stays generic across however many sites a dashboard is ever viewed
-- for. Read by the builder's scheduler to find sites whose open day it should keep a
-- fresh (<=60s, DAYSTATE_OPEN_DAY) state for. One row per site — a later view simply
-- advances last_viewed_at, it does not accumulate history; nothing here needs more than
-- "how recently was this site's dashboard looked at".
CREATE TABLE IF NOT EXISTS daystate_site_views (
    site_id        UUID PRIMARY KEY REFERENCES sites(id) ON DELETE CASCADE,
    last_viewed_at TIMESTAMPTZ NOT NULL
);

-- Scheduler query shape is "every site_id with last_viewed_at >= cutoff" — a plain
-- range scan on the one column that is not already the primary key.
CREATE INDEX IF NOT EXISTS idx_daystate_site_views_last_viewed_at
    ON daystate_site_views (last_viewed_at);

-- daystate_builder_heartbeat: a single row the active builder (the one holding the
-- cluster-wide advisory lock, see daystatebuilder.TryBuilderLock) overwrites every tick.
-- This is NOT the mutual-exclusion mechanism — the advisory lock already is, and it
-- self-releases on a crash or disconnect with no lease to outrun (the same argument
-- internal/database/sweeplock.go makes for the population sweep). It exists so a
-- human (or a probe) can ask "is the builder alive, and how stale is its work" with one
-- query, independent of whether Prometheus happens to be scraping this process at the
-- time — the same reason cmd/pulse-cdc exposes its own lag through /readyz rather than
-- only through a metric. `id` is pinned to 1 by the CHECK so this can never become a
-- row-per-something table by accident.
CREATE TABLE IF NOT EXISTS daystate_builder_heartbeat (
    id                   SMALLINT PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    updated_at           TIMESTAMPTZ NOT NULL,
    stale_days           INTEGER NOT NULL DEFAULT 0,
    oldest_stale_seconds DOUBLE PRECISION NOT NULL DEFAULT 0
);
