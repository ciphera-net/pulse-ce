-- 184_site_rejection_episodes.sql
--
-- The ledger behind "some of your events were not counted" — Phase 2c of the
-- site-watcher programme. Design: an internal note
-- §11b; ruling §13 Q4.
--
-- 🔑 WHY AN EPISODE TABLE AND NOT A COLUMN ON `sites`. The same reason
-- 183_site_install_episodes.sql gives: a notification must be sent ONCE per run
-- of trouble, and "once" needs a stable key that outlives a pod restart, a
-- redeploy and a second replica. A column can hold a flag; only a row can hold
-- an episode with a start to key on.
--
-- ⚠️ ONE DIFFERENCE FROM 183, AND IT IS THE INTERESTING ONE. An install-silence
-- episode's `started_at` is a REAL FACT about the world — the instant of the
-- last event before the quiet — so it is stable no matter when the notifier
-- first looked. A rejection has no such instant: the condition is "an alarming
-- drop occurred within a rolling seven-day window", and the earliest alarming
-- day in that window MOVES as the window rolls. Keying on it would mint a new
-- dedup key every day and send a card every day.
--
-- So `started_at` here is the instant the episode was FIRST OBSERVED, and it is
-- immutable for the life of the episode. That makes the dedup key stable, which
-- is the only property it has to have. It also means `started_at` is NOT "when
-- the rejections began" and must never be rendered as though it were — the
-- payload carries the causes, not a duration.
--
-- `causes` is stored because the card must be reproducible: the notification
-- says what was true when the episode opened, and a later pass that finds a
-- different set does not rewrite history.
--
-- ⚠️ ONE CARD PER EPISODE, so a cause that APPEARS mid-episode is not announced.
-- Deliberate, and the trade-off is stated in the design doc: the alternative is
-- keying dedup on (episode, cause-set), which announces up to 7 times per
-- episode as the set flaps. The live tab always shows the current set; the card
-- exists to make somebody look at it.

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS site_rejection_episodes (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id    UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    -- The instant a pass first saw alarming rejections for this site. Immutable.
    started_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- The instant a pass first saw none. NULL while the episode is open.
    ended_at   TIMESTAMPTZ,
    -- The customer-facing causes as at open time: a subset of
    -- {plan_ceiling, rate_limited, outdated_script}, in the published order.
    -- 🔴 NEVER an internal reason slug. The API's ingestdrops.CustomerCauses is
    -- the only writer, and Iris's payload schema enum refuses anything else at
    -- produce time.
    causes     TEXT[] NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT ck_site_rejection_episodes_causes CHECK (
        cardinality(causes) BETWEEN 1 AND 3
        AND causes <@ ARRAY['plan_ceiling','rate_limited','outdated_script']::TEXT[]
    )
);

CREATE INDEX IF NOT EXISTS idx_site_rejection_episodes_site_started
    ON site_rejection_episodes(site_id, started_at DESC);

-- One open episode per site, enforced by the database rather than by the job —
-- two replicas racing a pass must not be able to open two.
CREATE UNIQUE INDEX IF NOT EXISTS uq_site_rejection_episodes_open
    ON site_rejection_episodes(site_id) WHERE ended_at IS NULL;

COMMENT ON TABLE site_rejection_episodes IS
    'One row per run of alarming ingest rejections for a site. started_at = when a pass FIRST OBSERVED it (not when rejections began — a rolling window has no such instant), ended_at = when a pass first saw none. Written by internal/rejectedevents; the notification dedup key is (site_id, started_at).';
