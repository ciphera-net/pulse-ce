-- 186_page_daily.sql — the per-page daily rollup.
--
-- Design: an internal note §4.
-- Parent: an internal note §5.3.
--
-- ══════════════════════════════════════════════════════════════════════════
-- 🔴 WHY THIS TABLE EXISTS: "WHEN THIS PAGE WAS DOING WELL" IS NOT ANSWERABLE
--    FROM RAW EVENTS, AND NEVER WILL BE.
-- ══════════════════════════════════════════════════════════════════════════
-- Every per-page figure in the product today is an ad-hoc `GROUP BY path` over
-- raw `events` with the caller's date range. Raw events are destroyed two ways:
-- a per-site row DELETE past that site's own `sites.data_retention_months`
-- (internal/database/sites.go, PurgeExpiredEventsBatch), and a whole-month
-- partition DROP once the MAX retention across ALL sites has elapsed for that
-- month. So a "peak" read from raw events silently means "peak within whatever
-- this site's retention has not yet destroyed" — a different question on every
-- site and a moving one on all of them.
--
-- The deleted decaychecker (e616895, removed in 6740bdb) is what that produces:
-- it divided a 90-day raw COUNT by a 30-day raw COUNT with no per-day
-- normalisation, so a PERFECTLY FLAT page scored 66.7% "decay" against a <60%
-- threshold — forever, on every page of every site. Every percentage it ever
-- displayed was inflated about threefold. The replacement compares a rate to a
-- rate, and it reads them from HERE and nowhere else.
--
-- 🔑 THE COST OBJECTION DOES NOT SURVIVE THE MEASUREMENT. Production's entire
-- 185-day history is 64,933 pageview events across 1,051 distinct paths, which
-- is 12,640 (site, day, path) tuples — 19% of the row count it summarises, about
-- a megabyte. The ratio IMPROVES as traffic grows: a busier day adds events to
-- existing tuples rather than new ones.
--
-- ⚠️ `date` IS THE SITE'S LOCAL CALENDAR DAY, never UTC. This is the
-- daily_stats landmine one table over: eight of the eleven production sites are
-- not on UTC, and a UTC-bucketed page rollup would disagree with every other
-- per-page number in the product. Bucketing correctly rather than in UTC moves
-- 119 tuples out and 121 in — small, and wrong in a way nobody would ever catch
-- by looking.
--
-- ⚠️ `visitors` IS `COUNT(DISTINCT session_id)`, exactly as daily_stats computes
-- it (internal/aggregator/aggregator.go), so the two agree. NOT the
-- COALESCE(MIN(visitor_id), session_id) multi-day dedup the public API uses —
-- that would make every page's visitor count disagree with the site's own daily
-- figure for the same day. Within one site-local day a session IS the visitor.
--
-- ⚠️ `path` is the RAW path. Query strings were already excluded from a pageview
-- by the 04-09 tracker change (only a PATH change is a navigation), so no
-- normalisation is needed here — and adding one would make this rollup disagree
-- with the live `GROUP BY path` queries it is meant to be consistent with.
--
-- DELIBERATELY MINIMAL: no bounce_rate, no avg_duration, no engagement score.
-- Each of those is a DEFINITION that can change under the table — the 04-09
-- visit-duration rebuild is the precedent, where `duration` changed meaning and
-- every stored row before the cutover became a bounded estimate. A decay
-- detector needs neither, and a column nobody reads cannot be got wrong.

SET lock_timeout = '5s';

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

-- The detector's read is "one path's daily series, newest first", so the index
-- leads on (site_id, path) and orders by date. The PRIMARY KEY, which leads on
-- (site_id, date), serves the aggregator's own per-day rewrite instead. Both
-- shapes are used; neither serves the other.
CREATE INDEX IF NOT EXISTS idx_page_daily_site_path_date
    ON page_daily(site_id, path, date DESC);

COMMENT ON TABLE page_daily IS
    'Per-page daily rollup, bucketed by the SITE''s local calendar day. Written by internal/aggregator on its existing 1-minute ticker, with the same 3-day rolling recompute and the same conviction self-heal as daily_stats. visitors = COUNT(DISTINCT session_id) within the day, matching daily_stats. Exists because a page''s peak cannot be read from raw events, which purge per-site and by partition drop.';
