-- 187_site_page_decay_episodes.sql — one row per PAGE decay episode.
--
-- Design: an internal note
-- §5.2 (the backtest number this phase was not allowed to ship without) and
-- §10. Sibling: 185_site_traffic_episodes.sql, whose shape this follows.
--
-- ══════════════════════════════════════════════════════════════════════════
-- 🔴 THE GRAIN IS (site, path) AND THE NOTIFICATION IS PER SITE. BOTH.
-- ══════════════════════════════════════════════════════════════════════════
-- This is the one thing about this table that is not obvious, and getting it
-- backwards produces exactly the failure the programme exists to prevent.
--
-- DEDUP is per page: a page that has been sliding for a month must be announced
-- once, not once per pass, so the open episode is keyed on (site_id, path).
--
-- The NOTIFICATION is per site: the backtest found FIVE decayed pages on ONE
-- site, and five separate cards about "a page is losing traffic" is one piece
-- of news told five times. Phase 4 measured the same thing one level down —
-- eight firing days were four events, "and the second message is the one that
-- teaches them to ignore the first". So internal/pagedecaywatch opens an
-- episode per page and then produces ONE event per site listing the episodes
-- that opened in that pass. iris type key `site_pages_decayed` is plural for
-- this reason.
--
-- first_day is the CLOSED site-local day the page was first judged decayed. It
-- MUST NOT MOVE once written — the ON CONFLICT below refreshes the figures and
-- touches updated_at only. A moving first_day would mint a new dedup key every
-- pass, which is the bug the episode exists to prevent.
--
-- opened_at is when a pass first OBSERVED the episode, and it is what the
-- notifier's NOT_BEFORE floor compares against — never first_day, which can be
-- weeks old on the day the feature is switched on. Episodes recorded before the
-- floor are a true ledger, not a backlog of alarms.
--
-- ⚠️ recent and baseline are stored AS MEASURED when the episode opened, and
-- refreshed while it stays open. They are MEDIANS of daily pageviews — the same
-- statistic on both sides, which is load-bearing rather than tidy: the first
-- version of this detector compared a recent median against a 90th PERCENTILE
-- and fired on 39 of 48 judged production paths, including a page whose two
-- windows held identical medians. The column is `baseline` and not `peak`
-- because it is not a peak.
--
-- ended_at IS NULL = the page is still decayed. The partial unique index makes
-- "at most one open episode per (site, path)" a database invariant rather than
-- a job's promise.

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS site_page_decay_episodes (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id    UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    path       TEXT NOT NULL,
    first_day  DATE NOT NULL,
    recent     DOUBLE PRECISION NOT NULL,
    baseline   DOUBLE PRECISION NOT NULL,
    opened_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    ended_at   TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_site_page_decay_episodes_site_day
    ON site_page_decay_episodes(site_id, first_day DESC);
CREATE UNIQUE INDEX IF NOT EXISTS uq_site_page_decay_episodes_open
    ON site_page_decay_episodes(site_id, path) WHERE ended_at IS NULL;

COMMENT ON TABLE site_page_decay_episodes IS
    'One row per page-decay episode. Dedup grain is (site_id, path) so a sliding page is announced once; the NOTIFICATION is per site, batching the episodes opened in one pass, because five decayed pages on one site is one piece of news. recent/baseline are medians of daily pageviews, the same statistic on both sides. Written by internal/pagedecaywatch.';
