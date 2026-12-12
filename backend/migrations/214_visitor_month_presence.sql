-- 214_visitor_month_presence.sql — PULSE-182 Lane V (round 3): an EXACT, O(months-touched)
-- replacement for ListVisitors' pager total, which today is `COUNT(*) OVER ()` on a GROUP BY
-- vkey,vmonth over every visit_rollup row in the requested range.
--
-- ROOT CAUSE, measured on the 10M-pageviews/month fixture (pulse-loadtest-run3, 2-vCPU, not
-- production): the TOTAL alone — `COUNT(DISTINCT (vkey, vmonth))` over 30 days of
-- visit_rollup (4,550,082 rows, 2,543,547 distinct (vkey,vmonth) pairs) — costs 7.1s even as a
-- plain HashAggregate (35.7s as a literal COUNT(DISTINCT), which sorts instead). Giving
-- Postgres unlimited work_mem removes the disk spill but NOT the cost: building a 2.5M-group
-- hash table over a 4.5M-row scan is the floor, not a tuning parameter. Migration 210's index
-- fixed the SCAN (narrowing it to the requested date range); it cannot fix the GROUP BY, because
-- the group cardinality IS the row cardinality here — almost every visitor in this fixture
-- appears on only 1.5 days on average, so there is nothing for an index to deduplicate.
--
-- THE FIX: stop computing the distinct count from row-grain data at READ time, and instead
-- maintain, at WRITE time, a compact PRESENCE RECORD per (site, identity-month, visitor) — one
-- row per (vkey, vmonth) EVER, not one row per day or per visit. `active_days` is a bitmask:
-- bit (d-1) is set iff this vkey had at least one visit_rollup row on day `d` of that calendar
-- month. A month has at most 31 days, so a 32-bit INTEGER is never short a bit.
--
-- This turns "how many distinct visitors were active in [from, to)" into: for each calendar
-- month that [from, to) overlaps, build the bitmask of its own days inside the overlap, and
-- COUNT(*) FROM visitor_month_presence WHERE site_id=$ AND vmonth=$ AND (active_days & $mask)
-- <> 0 — a filtered scan with NO grouping, NO hashing and NO sort, over a table whose row
-- count is bounded by DISTINCT IDENTITIES for that month (2,543,547 here), never by how many
-- days or visits they generated. Summing across the (at most a handful of) overlapped months
-- is safe without double-counting: identity resets every calendar month (visitor_id rotates,
-- PULSE-182's own migration 163), so a literal vkey string belongs to exactly one vmonth in
-- practice, and the table's PRIMARY KEY makes that structural, not merely likely.
--
-- idx_visitor_month_presence_count below makes that filtered COUNT(*) an INDEX-ONLY scan —
-- every column the filter and the count need (site_id, vmonth, active_days) lives in the
-- index, so Postgres never has to visit the heap at all. The PRIMARY KEY alone could not do
-- this: it has no `active_days`, so a PK-only scan would still fetch every qualifying row's
-- live tuple off the heap just to read the one column the filter actually needs.
--
-- WRITER: internal/aggregator/rollup_visits.go's writeVisitsDay maintains this table in the
-- SAME transaction as its visit_rollup day-rewrite — see that file's maintainVisitorMonthPresence
-- for how a day's bit is SET for the day's current vkeys and CLEARED for whatever vkey the
-- SAME rewrite just dropped (a conviction pruning that day's only visit_rollup row for them),
-- without ever re-scanning the rest of the month: the day-rewrite already knows exactly which
-- vkeys existed before and after it, because visit_rollup itself is keyed (site_id, date, …).
--
-- This is per-PERSON data, like visit_rollup (migration 208) — it follows the site's own
-- retention purge and the conviction self-heal in the same way. The retention worker purges it
-- with visit_rollup, markers first (internal/database/visitor_presence_purge.go), so a purged
-- day is never counted by the total after its rows are gone (round-3 pre-deploy review,
-- 02-10-2026; the purge had been deferred, and sites live since 13-03-2026 under the 6-month
-- default were already reaching their cutoff).
--
-- The writer keeps the bits right by DIFFING each day's vkeys before and after its rewrite, which
-- is exact only while nothing else changes visit_rollup. The backfill rebuilds every month it
-- writes from visit_rollup itself (internal/aggregator/presence_rebuild.go), which repairs
-- anything that did, and a test fails the build if new code writes these tables or visit_rollup.
--
-- LOCK: visitor_month_presence is a brand-new, empty table — CREATE TABLE takes no lock any
-- existing table or writer can block on, and the index build below runs against zero rows
-- (instant), so this migration has no effect on any already-deployed table's availability.
--
-- ROLLBACK: rollback/214_rollback_visitor_month_presence.sql drops the table (and its index
-- with it).

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS visitor_month_presence (
    site_id     UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    vmonth      TEXT NOT NULL,
    vkey        TEXT NOT NULL,
    active_days INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (site_id, vmonth, vkey)
);

-- Covering index: (site_id, vmonth) is the filter prefix every reader uses, and INCLUDE
-- carries active_days along so the filter + COUNT(*) never has to leave the index.
CREATE INDEX IF NOT EXISTS idx_visitor_month_presence_count
    ON visitor_month_presence (site_id, vmonth) INCLUDE (active_days);

-- Coverage marker (round-3 review, 02-10-2026): one row per (site, local day) whose presence bits
-- the writer has maintained, written in the SAME transaction as that maintenance. A day rolled up
-- before this table existed has visit_rollup rows but no presence bits, and a presence-based total
-- would silently undercount it; ListVisitors uses presence only when every closed day in the
-- range has a row here, and otherwise counts exactly the old way.
CREATE TABLE IF NOT EXISTS visitor_presence_days (
    site_id UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    date    DATE NOT NULL,
    PRIMARY KEY (site_id, date)
);

COMMENT ON TABLE visitor_month_presence IS
    'PULSE-182 Lane V (round 3): one row per (site, identity-month, visitor) EVER active, with active_days a bitmask of which days of that month (bit d-1 = day d). Maintained incrementally by internal/aggregator''s writeVisitsDay alongside visit_rollup (migration 208) so ListVisitors'' pager total can be computed as a filtered COUNT(*) instead of a GROUP BY over every visit row in range. Per-person data: follows the site''s retention purge and the conviction self-heal, like visit_rollup.';
