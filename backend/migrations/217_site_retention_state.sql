-- 217_site_retention_state.sql — PULSE-182 round 3 (third pre-deploy review, 02-10-2026): how far back
-- each site's raw events have actually been purged, recorded by the retention worker and never moved
-- backwards.
--
-- WHY. The rollup writer refuses to recompute a day whose raw events are gone (aggregator.ErrRollupDayFrozen):
-- recomputing it would overwrite the aggregates kept for it with zeros, which the 01-10-2026 backfill did to
-- one site's 15 already-purged days. The first version of that freeze derived "gone" from the site's CURRENT
-- data_retention_months. A customer can raise that setting at any time (the settings page checks only the
-- plan ceiling), and raising it moved the cutoff back over days whose events were already deleted under the
-- old setting, so the next dirty mark zeroed them (reproduced). What has been purged is a fact about the past,
-- not a function of today's setting: the purge records it here BEFORE it deletes, with GREATEST, and the
-- freeze uses the later of this and the current cutoff (database.RollupsFrozenBefore).
--
-- INITIAL VALUE. Every site with a retention gets the cutoff its setting gives now, the same arithmetic as
-- database.EventsRetentionCutoff (months*365*24/12 hours, integer division, as the purge has always used).
-- That is exact for production on 02-10-2026: measured that day, no site's events are purged later than its
-- current cutoff (no site has raised its retention since its data began). A site with retention 0 keeps
-- everything and gets no row.
--
-- LOCK: a new table. Its foreign key takes a brief SHARE ROW EXCLUSIVE on sites (as 214's tables do), which
-- waits only for in-flight writes to sites; lock_timeout bounds it.
--
-- ROLLBACK: rollback/217_rollback_site_retention_state.sql drops the table, and only together with reverting
-- the binary: the writer, the month rebuild and the retention worker of this build use it on every pass and
-- fail without it. (A missing ROW is fine: database.RollupsFrozenBefore reads it as no watermark.)

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS site_retention_state (
    site_id              UUID PRIMARY KEY REFERENCES sites(id) ON DELETE CASCADE,
    events_purged_before TIMESTAMPTZ NOT NULL
);

COMMENT ON TABLE site_retention_state IS
    'Per site, the instant before which raw events have been purged; written by the retention worker before it deletes, never moved backwards. The rollup writer never recomputes a day starting before it.';

INSERT INTO site_retention_state (site_id, events_purged_before)
SELECT id, now() - make_interval(hours => data_retention_months * 365 * 24 / 12)
  FROM sites
 WHERE data_retention_months > 0
ON CONFLICT (site_id) DO NOTHING;
