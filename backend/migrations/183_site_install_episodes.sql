-- 183: site_install_episodes — when a site's tracking script went quiet, and
-- when it came back (14-09-2026; design: an internal note §11b).
--
-- WHY A TABLE. The install-health checker (internal/installhealth) is
-- level-triggered and fleet-wide: every pass recomputes "which sites are silent
-- right now" and remembers nothing. That is enough to page an operator once and
-- nothing like enough to tell a CUSTOMER once. A customer-facing alarm needs an
-- EPISODE — a start it can key its notification on, so two replicas and a
-- thousand hourly passes produce one message rather than one per pass, and an
-- end it can report, so "your script is back" can say how long the silence
-- lasted. uptime_incidents (migration 135) is the precedent and the template.
--
-- started_at is the site's last_event_at at the moment silence was observed:
-- the instant the silence BEGAN, not the instant a job noticed it. It is the
-- episode component of the dedup key and must never move once written — the
-- ON CONFLICT in database.OpenInstallSilenceEpisode touches updated_at only.
--
-- opened_at is when a pass first observed the episode. The notifier's
-- NOT_BEFORE floor compares against it, so enabling the feature does not
-- announce every historically silent site at once — episodes opened during the
-- shadow period are a true ledger, never a backlog of alarms.
--
-- ended_at IS NULL = still silent. The partial unique index makes "at most one
-- open episode per site" a database invariant rather than a job's promise.

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS site_install_episodes (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id    UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    started_at TIMESTAMPTZ NOT NULL,
    opened_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    ended_at   TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_site_install_episodes_site_started
    ON site_install_episodes(site_id, started_at DESC);
CREATE UNIQUE INDEX IF NOT EXISTS uq_site_install_episodes_open
    ON site_install_episodes(site_id) WHERE ended_at IS NULL;

COMMENT ON TABLE site_install_episodes IS
    'One row per silence episode of a site''s tracking script: started_at = the last event before the silence, ended_at = the first event after it (NULL while silent). Written by internal/installsilent; the notification dedup key is (site_id, started_at).';
