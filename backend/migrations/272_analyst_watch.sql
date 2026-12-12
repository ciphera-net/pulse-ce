-- 272_analyst_watch.sql — Analyst's weekly watcher: what it judged, the changes it opened, and the weeks it must not
-- judge across (PUL-78; design an internal note §10.2; rulings 14-11-2026,
-- §9.1: weekly, 30% clear of chance). The judgement is internal/analystwatch; the job that writes these tables is the
-- watcher job, which is absent without ANALYST_WATCH_NOT_BEFORE and tells nobody before that floor.
--
-- analyst_watch_verdicts   one row per site and closed site-local week (week = its Monday), written once. It stops
--                          an hourly pass from judging a week again, it is what the fleet check reads, and it is the
--                          shadow record read against the dashboard before the floor. usual, change and z are NULL
--                          when the week was not judged that far: a missing measurement is NULL, never 0.
-- analyst_watch_episodes   one row per change the watcher opened; at most one open (closed_week NULL) per site, a
--                          database invariant. opened_week MUST NOT MOVE once written: the episode's id is the dedup
--                          key of anything told about it. opened_at is when a pass first saw it, and it is what the
--                          floor compares against: an episode opened before ANALYST_WATCH_NOT_BEFORE is never told.
--                          closed_reason says why it closed: a judged steady week, a flag the other way (reversed),
--                          or a fleet hold of the week it opened in, which also means it is never told.
-- analyst_watch_resets     weeks a baseline must not reach across, for every site: a fleet hold the watcher recorded,
--                          or a week an operator marked because a change to how Pulse counts shipped in it.
--
-- Site holds (an audited collection change, a timezone change, an import, an analytics reset) are not stored here:
-- they are read from where they already live.
--
-- RESET AND DELETE: verdicts and episodes are deleted when a site's analytics are reset (analyticsDerivedTables: they
-- quote, or were opened from, the figures the reset erases; the reset is itself a site hold) and go with the site.
--
-- LOCK: two new tables reference sites, each taking a brief SHARE ROW EXCLUSIVE lock on sites, bounded by the
-- lock_timeout below.
--
-- OWNER: the migrating role (pulse_owner in production); pulse-backend's runtime credential gets SELECT, INSERT,
-- UPDATE and DELETE from pulse_owner's default privileges on public tables. No grant of its own.
--
-- ROLLBACK: rollback/272_rollback_analyst_watch.sql (the binary reverted first).

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS analyst_watch_verdicts (
    site_id   UUID             NOT NULL REFERENCES sites (id) ON DELETE CASCADE,
    week      DATE             NOT NULL,
    judged    BOOLEAN          NOT NULL,
    reason    TEXT,
    visitors  INTEGER          NOT NULL CHECK (visitors >= 0),
    usual     DOUBLE PRECISION,
    change    DOUBLE PRECISION,
    z         DOUBLE PRECISION,
    direction TEXT             NOT NULL CHECK (direction IN ('steady', 'fall', 'rise')),
    judged_at TIMESTAMPTZ      NOT NULL DEFAULT now(),
    PRIMARY KEY (site_id, week),
    CHECK (EXTRACT(ISODOW FROM week) = 1),
    CHECK (judged = (reason IS NULL)),
    CHECK (reason IS NULL OR reason IN ('no_history', 'zero_week', 'below_floor', 'fleet_reset', 'site_hold')),
    CHECK (judged OR direction = 'steady'),
    CHECK (NOT judged OR (usual IS NOT NULL AND change IS NOT NULL AND z IS NOT NULL))
);

CREATE INDEX IF NOT EXISTS idx_analyst_watch_verdicts_week ON analyst_watch_verdicts (week);

CREATE TABLE IF NOT EXISTS analyst_watch_episodes (
    id          UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id     UUID        NOT NULL REFERENCES sites (id) ON DELETE CASCADE,
    direction   TEXT        NOT NULL CHECK (direction IN ('fall', 'rise')),
    opened_week DATE        NOT NULL CHECK (EXTRACT(ISODOW FROM opened_week) = 1),
    closed_week DATE        CHECK (closed_week IS NULL OR (EXTRACT(ISODOW FROM closed_week) = 1 AND closed_week > opened_week)),
    closed_reason TEXT      CHECK (closed_reason IN ('steady', 'reversed', 'fleet_hold')),
    opened_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK ((closed_week IS NULL) = (closed_reason IS NULL))
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_analyst_watch_episodes_open ON analyst_watch_episodes (site_id) WHERE closed_week IS NULL;
CREATE INDEX IF NOT EXISTS idx_analyst_watch_episodes_site_week ON analyst_watch_episodes (site_id, opened_week DESC);

CREATE TABLE IF NOT EXISTS analyst_watch_resets (
    week       DATE        NOT NULL CHECK (EXTRACT(ISODOW FROM week) = 1),
    cause      TEXT        NOT NULL CHECK (cause IN ('fleet_hold', 'operator')),
    note       TEXT        NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (week, cause)
);

COMMENT ON TABLE analyst_watch_verdicts IS
    'One row per site and closed site-local week (week = its Monday), written once by the Analyst watcher job; usual, change and z are NULL when the week was not judged that far. Design: an internal note';
COMMENT ON TABLE analyst_watch_episodes IS
    'One row per change the Analyst watcher opened; at most one open per site; opened_week never moves (the id is the dedup key); opened_at is compared with ANALYST_WATCH_NOT_BEFORE.';
COMMENT ON TABLE analyst_watch_resets IS
    'Weeks no baseline may reach across, for every site: fleet holds the watcher recorded and weeks an operator marked as a change in how Pulse counts.';
