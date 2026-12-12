-- 185_site_traffic_episodes.sql — one row per traffic-change EPISODE.
--
-- Design: an internal note §2; the model
-- that decides "unusual" is an internal note,
-- whose §6a carries the backtest number this phase was not allowed to start
-- without.
--
-- ══════════════════════════════════════════════════════════════════════════
-- 🔴 THIS TABLE EXISTS BECAUSE THE BACKTEST MEASURED THE PROBLEM IT SOLVES.
-- ══════════════════════════════════════════════════════════════════════════
-- Over all of production the baseline fired on EIGHT days — and those eight
-- days are FOUR events: a five-day surge in July (3 firing days), a five-day
-- collapse in late August (3), and two separate September drops. Without an
-- episode a customer is told eight times about four things, and the second
-- message is the one that teaches them to ignore the first.
--
-- So the dedup key is the episode's FIRST DAY, exactly as uptime keys its
-- notifications on the incident's start and the install watcher on the last
-- event before the silence. Iris's UNIQUE INDEX on (product, dedup_key) is the
-- guarantee; this table is what makes the key stable across passes.
--
-- 🔑 DIRECTION IS PART OF THE KEY, and that is not symmetry for its own sake.
-- A site that falls and later rises is two separate pieces of news. Without the
-- direction in the key, the rise would be deduped away by the fall's still-open
-- episode — and the rise is exactly the message that says the fall is over,
-- which matters more here than anywhere because there is deliberately no
-- recovery leg (design §3).
--
-- first_day is the CLOSED site-local day the episode began — a date, not a
-- timestamp, because that is the unit the whole model judges in and the unit
-- the card names. It must never move once written: the ON CONFLICT below
-- touches updated_at and the observed/expected figures only.
--
-- opened_at is when a pass first OBSERVED the episode. The notifier's
-- NOT_BEFORE floor compares against it, never against first_day, so enabling
-- the feature cannot announce months of history at once. Episodes opened during
-- the shadow period are a true ledger, not a backlog of alarms.
--
-- ⚠️ observed and expected are stored AS MEASURED WHEN THE EPISODE OPENED, and
-- are refreshed on each pass while it stays open. A retroactive Cerberus
-- conviction can change a day's figures after it was judged (baseline design
-- §4.5), so the card's numbers come from here rather than being recomputed at
-- render time — a notification must not silently become a claim about numbers
-- nobody can reproduce.
--
-- ended_at IS NULL = the condition still holds. The partial unique index makes
-- "at most one open episode per (site, direction)" a database invariant rather
-- than a job's promise.

SET lock_timeout = '5s';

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
