-- 208_visit_rollup.sql — PULSE-182 Lane V: the per-site-local-day VISIT rollup behind the
-- Visitors surface (ListVisitors, GetVisitorProfile, ListVisitorVisits, VisitorAttributes —
-- internal/database/visitors.go).
--
-- Architecture verdict: an internal note
-- ("ship Design C"). Design: .../design-C-free.md §2. Ruling D7
-- (an internal note §6a, 01-10-2026 ~11:20 CEST):
-- 30 days had to work that night, not a 7-day cap.
--
-- ══════════════════════════════════════════════════════════════════════════
-- 🔴 THIS IS A SECOND, DELIBERATELY SEPARATE, "VISIT" POPULATION FROM
--    dashboard_daily/dimension_daily's rollup_visits (migration 207).
-- ══════════════════════════════════════════════════════════════════════════
-- The dashboard's visit boundaries are computed over PAGEVIEW-ONLY events
-- (internal/aggregator/rollups.go's buildRollupTempTables: `AND event_name = 'pageview'`).
-- The Visitors surface's visitorScopeCTEs (internal/database/visitors.go) has NO such
-- filter — a custom event can bridge what would otherwise be a >30-minute gap between two
-- pageviews, merging two dashboard "visits" into one Visitors "visit". This is a real,
-- already-existing discrepancy in production code (confirmed directly against both
-- functions' source by the PULSE-182 architecture panel, judge.md §0), not a hypothetical.
-- Reusing dashboard_daily's rollup_visits here would silently redefine "visit" for the
-- people viewing this surface. So `visit_rollup` is written by its OWN raw-events pass
-- (internal/aggregator/rollup_visits.go, writeVisitsDay) over the UNFILTERED population —
-- a literal persistence of visitorScopeCTEs + visitorAggCTE + visitorProfileVisitsCTE, never
-- a repurposing of the dashboard's rollup_visits. TestVisitRollupPopulationDiffersFromDashboard
-- pins this as a regression test: a custom event bridging a pageview gap must keep ONE row
-- here while the SAME session shows TWO visits in dashboard_daily for that day.
--
-- ══════════════════════════════════════════════════════════════════════════
-- GRAIN: one row per (site, site-local day, session, visit). Per-PERSON data —
--        unlike dashboard_daily/dimension_daily, this is NOT retention-exempt.
-- ══════════════════════════════════════════════════════════════════════════
-- It carries session_id, vkey and per-visit dimensions — the same standard as raw
-- `events`. It MUST follow the site's own data-retention purge, in the same pass that
-- purges raw events for that (site, date) range (internal/retention/purge.go,
-- PurgeExpiredVisitRollupBatch — wired into purgeSitesParallel alongside
-- PurgeExpiredEventsBatch, the same per-site cutoff). A request beyond retention finds
-- nothing in either table: consistent, not new behaviour. It is rewritten by the
-- conviction self-heal exactly like dashboard_daily/dimension_daily (dirty-marking is the
-- RollupWriter's job once rollup_state gains its per-kind column — this table's writer
-- function, writeVisitsDay, is a plain per-site-day function with no dirty-marking logic
-- of its own, matching the writer-integration contract every PULSE-182 lane builds to).
--
-- `date` is the site's LOCAL CALENDAR DAY — same landmine as dashboard_daily: a per-site
-- timezone change re-buckets that site's history, and a stale read silently disagrees with
-- every other per-day number in the product.
--
-- started_at/ended_at are MIN/MAX(timestamp) over ALL events in the visit (not just
-- pageviews) — entry_path/referrer come from the earliest PAGEVIEW, exit_path from the
-- latest PAGEVIEW, and the nine dimension columns (country..timezone) come from the row
-- with MAX(timestamp) over every event in the visit (the visit's own "most recent
-- observed" row) — reproducing visitorAttributesQuery's "latest observed" semantics
-- exactly: the visit holding the globally-latest event in a requested range is, by
-- construction, the one with the largest ended_at, and that visit's own latest-within-it
-- row IS that global-latest event. Composed from the SAME exported Go constants the live
-- queries use (VisitMarksCTE, VisitDurationExpr, VisitSignalExpr,
-- internal/database/dimension_rates.go) so a future change to any of them changes the
-- rollup and the live query together, by construction.
--
-- duration/has_duration_signal: VisitDurationExpr/VisitSignalExpr verbatim — duration is
-- NULL for a visit with no measured page (never a fabricated zero, F11).
--
-- No HyperLogLog here: readers aggregate a bounded set of rows (one roster page, one
-- visitor's profile/visits) with an exact `COUNT(DISTINCT vkey)`/GROUP BY, never the
-- whole-range exact-vs-sketch tradeoff dashboard_daily's headline needs.

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS visit_rollup (
    site_id             UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    date                DATE NOT NULL,
    session_id          TEXT NOT NULL,
    visit_no            INT NOT NULL,
    vkey                TEXT NOT NULL,
    vmonth              TEXT NOT NULL,
    started_at          TIMESTAMPTZ NOT NULL,
    ended_at            TIMESTAMPTZ NOT NULL,
    pageviews           INT NOT NULL DEFAULT 0,
    events              INT NOT NULL DEFAULT 0,
    duration            DOUBLE PRECISION,
    has_duration_signal BOOLEAN NOT NULL DEFAULT false,
    entry_path          TEXT,
    exit_path           TEXT,
    referrer            TEXT,
    country             TEXT,
    region              TEXT,
    city                TEXT,
    device_type         TEXT,
    browser             TEXT,
    os                  TEXT,
    language            TEXT,
    screen_resolution   TEXT,
    timezone            TEXT,
    computed_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (site_id, date, session_id, visit_no)
);

-- The roster/profile/visits/attributes readers all look up "every visit of one vkey in a
-- date range" (ListVisitors groups by vkey across (site_id, date) too, but reads via the
-- PK's own (site_id, date) prefix for its range scan — this index serves the three
-- point-lookup surfaces: GetVisitorProfile, ListVisitorVisits, VisitorAttributes).
CREATE INDEX IF NOT EXISTS idx_visit_rollup_vkey ON visit_rollup (site_id, vkey, date);

COMMENT ON TABLE visit_rollup IS
    'Site x site-local-day x (session, visit) rollup behind the Visitors surface (ListVisitors, GetVisitorProfile, ListVisitorVisits, VisitorAttributes). Written by internal/aggregator''s writeVisitsDay from the UNFILTERED (all-event-name) population — deliberately NOT the same population as dashboard_daily''s pageview-only rollup_visits, since visitorScopeCTEs has no event_name filter and a custom event can bridge a pageview gap the dashboard would count as two visits. Per-person data: follows the site''s own retention purge (internal/retention, PurgeExpiredVisitRollupBatch) and the conviction self-heal, unlike the retention-exempt dashboard_daily/dimension_daily.';
