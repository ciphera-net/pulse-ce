-- 207_dashboard_rollups.sql — the per-site-local-day dashboard rollups (PULSE-182).
--
-- Design: an internal note Rulings 01-10-2026
-- ~09:00 CEST (design §6a): D1 visitors by HyperLogLog (postgresql-hll, Apache-2.0, Citus-origin,
-- self-compiled into our own image, no network calls), D2 no dedicated node, D3 filters stay on
-- raw events (phase 2), D4 the trial gate stays shut until phase 1 ships and is measured.
--
-- ══════════════════════════════════════════════════════════════════════════
-- 🔴 WHY THIS EXISTS: THE HEADLINE AND EVERY BREAKDOWN CARD RE-SORT THE WHOLE
--    REQUESTED WINDOW FROM RAW `events` ON EVERY REQUEST, AND THAT COST SCALES
--    WITH WINDOW SIZE REGARDLESS OF HARDWARE (PULSE-162 load test).
-- ══════════════════════════════════════════════════════════════════════════
-- A visit cannot span two site-local days (session_id is salted with the site-local calendar
-- date; the visit-numbering query partitions strictly by session_id; the identity anchor refuses
-- to inherit a session across midnight — verified three independent ways,
-- an internal note §2). So pageviews, visits,
-- bounce_visits, and the duration/scroll numerator-denominator pairs are exactly additive across
-- site-local days when stored as sums and counts, never as a pre-divided rate — recombine at READ
-- time, across however many days a request spans. `visitors` is the one metric that is NOT
-- additive (a person who returns on day 3 and day 29 of the same identity month is one visitor,
-- not two) — see visitors_hll below.
--
-- ══════════════════════════════════════════════════════════════════════════
-- 🔑 THE SITE-LOCAL DAY, AGAIN. `date` is the site's LOCAL CALENDAR DAY, exactly
--    like daily_stats and page_daily — never UTC.
-- ══════════════════════════════════════════════════════════════════════════
-- Same landmine as both of those: a per-site timezone change re-buckets that site's history, and
-- a stale UTC-bucketed read silently disagrees with every other per-day number in the product.
-- Written by internal/aggregator's RollupWriter (rollups.go), its own loop on its own 30-60s
-- ticker and its own Redis distributed lock — DECOUPLED from the daily_stats/page_daily 1-minute
-- cycle (fix-round, 01-10-2026): a rollup write is materially more expensive than daily_stats'
-- own UPSERT, so riding that cycle meant every site paid the rollup cost every 60s regardless of
-- whether anything had changed. The writer still shares the site-local day boundary and
-- discovers sites the same way, but owns its own due-list (rollup_state, above) and its own
-- throttling rather than inheriting the daily_stats cycle's.
--
-- ══════════════════════════════════════════════════════════════════════════
-- 🔑 THE NUMERATOR/DENOMINATOR RULE. Every rate the dashboard shows (bounce_rate,
--    avg_duration, avg_scroll_depth, avg_visible_duration) is stored here as its
--    SUM and its COUNT, never as a pre-divided float.
-- ══════════════════════════════════════════════════════════════════════════
-- A pre-divided rate cannot be recombined across days without misweighting a slow day against a
-- busy one (exactly the trap daily_stats's own pre-divided bounce_rate/avg_duration fall into,
-- which is why GetTimeSeriesStats never sums daily_stats rows across a range — see
-- an internal note §4.1). The reader sums the
-- numerator and the denominator across whatever range it needs, in the site's resolved timezone,
-- then divides exactly once:
--   bounce_rate         = SUM(bounce_visits)                / NULLIF(SUM(visits), 0) * 100
--   avg_duration         = SUM(duration_sum)                 / NULLIF(SUM(duration_measured_visits), 0)
--   avg_scroll_depth     = SUM(scroll_sum)                    / NULLIF(SUM(scroll_count), 0)
--   avg_visible_duration = SUM(visible_sum)                   / NULLIF(SUM(visible_count), 0)
-- Each pair mirrors the SAME expressions every live read composes — VisitDurationExpr,
-- VisitSignalExpr (internal/database/dimension_rates.go) for duration, and AVG(scroll_depth) /
-- AVG(visible_duration) PER VISIT for the scroll/visible pair (themselves a mean of per-visit
-- means — stats.go ~363 — so scroll_sum/scroll_count is "sum of per-visit means" and "count of
-- non-null per-visit means", NOT a raw sum over every scroll-depth beacon). A day with no
-- signal-bearing visits stores 0/0, and the reader's NULLIF turns that into NULL — never a
-- fabricated zero (F11).
--
-- ══════════════════════════════════════════════════════════════════════════
-- 🔑 VISITORS: HyperLogLog, ruled (design §3, §6a option A).
-- ══════════════════════════════════════════════════════════════════════════
-- `visitors_day` is the EXACT COUNT(DISTINCT vkey) for that one day alone (vkey =
-- COALESCE(MIN(visitor_id), session_id) per visit, migration 163 — the SAME key the live headline
-- and every dimension card dedupe on). It answers a single-day request exactly and is the ground
-- truth `visitors_hll` is tested against. It is NOT summable across days (summing it overcounts
-- every returning visitor, exactly the mistake daily_stats.visitors and page_daily.visitors
-- already make for their session-keyed figures — see
-- an internal note §1).
--
-- `visitors_hll` is a mergeable HyperLogLog sketch of the SAME vkey set
-- (hll_add_agg(hll_hash_text(vkey))), built with ONE set of parameters, fixed estate-wide in
-- internal/database/hll.go (HLLAddAggExpr) so no second definition can drift:
--   log2m = 14        → 16,384 registers, ±0.81% standard error, ~10 KB per dense sketch
--   regwidth = 5       → the extension's default per-register width
--   expthresh = -1      → AUTO: Postgres chooses the explicit/sparse promotion point itself,
--                          so a day with few visitors stores them EXACTLY (no error at all)
--                          until the set is large enough that the error bound actually applies
--   sparseon = 1        → stay in the small sparse representation as long as possible; a day's
--                          sketch for a low-traffic value costs tens of bytes, not 10 KB
-- hll_union (the merge `||` operator, or hll_union_agg) is register-wise MAX and therefore
-- LOSSLESS: merging N days' sketches gives the same error bound as one sketch built directly over
-- the whole N-day set — the error does NOT compound with the number of days unioned (design §3,
-- option A row 1). A multi-day read merges the range's sketches and calls hll_cardinality() once;
-- a single-day read may use the exact visitors_day column instead, at the reader's discretion.
--
-- `hll` the extension and `hll` the Postgres type are both provided by `postgresql-hll` — not a
-- network-calling dependency, source code compiled into the database image we build and run (see
-- the image build: FROM the pinned postgres-main imageName, `apt-get install postgresql-16-hll`).
--
-- ══════════════════════════════════════════════════════════════════════════
-- dimension_daily: one row per (site, day, dimension, parent, value).
-- ══════════════════════════════════════════════════════════════════════════
-- `dimension` is one of: page, entry_page, exit_page, referrer, channel, country,
-- region (parent=country), city (parent=country), browser, os, device, screen_resolution,
-- language, language_group, timezone, utm_source, utm_medium, utm_campaign, goal
-- (value=event_name), campaign (the 5-tuple: value=utm_source, parent = utm_medium \x1f
-- utm_campaign \x1f utm_term \x1f utm_content, \x1f-joined because any of the four may itself
-- contain almost any character and GetCampaigns treats them as independent fields, never a
-- delimited string — \x1f, ASCII Unit Separator, is not a character any UTM value has ever been
-- observed or expected to contain). `parent` defaults to '' (not NULL) so the primary key's
-- uniqueness holds for every dimension without a NULL-handling special case — Postgres treats
-- NULL as distinct-from-itself in a way that would let two rows differing only in a NULL parent
-- collide silently; '' cannot.
--
-- Every value and metric at this grain must reproduce, for a single day, EXACTLY what the
-- corresponding live function in internal/database/stats.go returns for that day when summed
-- (counters) or recombined (rates) — see rollups.go's doc comment for the per-dimension mapping
-- and the two deliberate, narrow exceptions (entry_page/exit_page carry no bounce/duration, as
-- the live TopPage response for them does not either; goal's vkey is session-grain, not
-- visit-grain, matching GetGoalCounts exactly).

SET lock_timeout = '5s';

-- * The extension where the database has it (Cloud's Postgres image builds it in). A database without it, such as the
-- * standard Postgres a Community Edition install runs on, gets a stand-in type of the same name: both columns of this
-- * type are dropped again with their tables (migrations 234 and 242, the rollups retired with the move to
-- * ClickHouse), and the Community Edition drops the stand-in itself (community/008_hll_stand_in.sql). Added
-- * 08-12-2026; a database that already ran this migration never reads it again.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_available_extensions WHERE name = 'hll') THEN
        CREATE EXTENSION IF NOT EXISTS hll;
    ELSIF NOT EXISTS (SELECT 1 FROM pg_type WHERE typname = 'hll') THEN
        CREATE DOMAIN hll AS bytea;
    END IF;
END $$;

CREATE TABLE IF NOT EXISTS dashboard_daily (
    site_id                  UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    date                     DATE NOT NULL,
    pageviews                BIGINT NOT NULL DEFAULT 0,
    visits                   BIGINT NOT NULL DEFAULT 0,
    bounce_visits            BIGINT NOT NULL DEFAULT 0,
    duration_sum             DOUBLE PRECISION NOT NULL DEFAULT 0,
    duration_measured_visits BIGINT NOT NULL DEFAULT 0,
    scroll_sum               DOUBLE PRECISION NOT NULL DEFAULT 0,
    scroll_count             BIGINT NOT NULL DEFAULT 0,
    -- scroll_25/50/75/100: per-VISIT threshold counts, additive across days exactly like
    -- bounce_visits — GetScrollDepthDistribution's (stats.go ~581-611) COUNT(*) FILTER (WHERE
    -- max_depth >= N) over one visit's MAX(scroll_depth), stored so the scroll-depth-distribution
    -- card can read rollups for a multi-day range instead of falling back to a raw-events
    -- LAG/LEAD scan (the one gap the 24-09-2026 equivalence review found: PULSE-182 review, F3).
    -- scroll_count (above) is the MEAN pair's denominator and is NOT the same population — it
    -- counts visits with a non-null avg_scroll_depth, which is a narrower set than "every visit
    -- GetScrollDepthDistribution's session_max CTE sees" only in that the live query requires
    -- scroll_depth IS NOT NULL at the EVENT level, same filter rollup_visits already applies.
    scroll_25                BIGINT NOT NULL DEFAULT 0,
    scroll_50                BIGINT NOT NULL DEFAULT 0,
    scroll_75                BIGINT NOT NULL DEFAULT 0,
    scroll_100               BIGINT NOT NULL DEFAULT 0,
    -- scroll_total is GetScrollDepthDistribution's TotalSessions (really: visits) — the
    -- distribution's own denominator population, built from events with scroll_depth IS NOT NULL
    -- BEFORE visit-marking. That is a DIFFERENT population from scroll_count above (built from
    -- every pageview regardless of scroll_depth, then testing whether the per-visit AVG is
    -- non-null), so the two can disagree on how many visits qualify and scroll_total must be its
    -- own stored count, not reused from scroll_count.
    scroll_total              BIGINT NOT NULL DEFAULT 0,
    visible_sum              DOUBLE PRECISION NOT NULL DEFAULT 0,
    visible_count            BIGINT NOT NULL DEFAULT 0,
    visitors_day             BIGINT NOT NULL DEFAULT 0,
    visitors_hll             hll,
    computed_at               TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (site_id, date)
);

COMMENT ON TABLE dashboard_daily IS
    'Site x site-local-day rollup behind the unfiltered headline card. Written by internal/aggregator''s RollupWriter (rollups.go), its OWN loop independent of the daily_stats/page_daily cycle: same day boundary, same 3-day discovery window, same site-local calendar — but its own due-list, its own throttling and its own distributed lock (see rollup_state below). Rates are numerator/denominator pairs, never pre-divided — recombine and divide at read time, in the site''s resolved timezone, across however many days the request spans. visitors_day is exact for that one day; visitors_hll is a mergeable HyperLogLog sketch (log2m=14, ±0.81%) for multi-day unique-visitor reads — hll_union is lossless, so merging N days carries no more error than a single N-day sketch. scroll_25/50/75/100 are per-visit threshold counts (additive); scroll_sum/scroll_count remain the separate MEAN-of-per-visit-means pair GetScrollDepthDistribution''s sibling card (the average depth, not the distribution) already used.';

-- rollup_state (PULSE-182 phase 1 fix-round): the writer's persisted due-list and
-- dirty-marking bookkeeping, one row per (site, site-local day) it has ever written or been
-- asked to rewrite. There is no in-memory throttle any more — every writer instance reads this
-- table to decide what is due, so the schedule survives a restart and is shared (eventually)
-- across however many pulse-backend replicas exist.
--
-- computed_at / duration_ms: set together on every successful write. A NULL computed_at means
-- "never written" (always due). duration_ms feeds the "today" due-threshold (max(60s,
-- 10×duration_ms), so a slow site's own last cost sizes how long it is left alone).
--
-- 🔑 DUE-LIST ORDERING (current, PULSE-182 fix-round w3 A2+A3 — supersedes an earlier
-- "smallest last duration first" rule this comment used to state): THREE tiers, in order —
-- Today, Dirty, Closed (rollupTierToday/rollupTierDirty/rollupTierClosed, rollup_writer.go).
-- WITHIN the today tier, ascending `within` (A2's due_at — the MOST overdue, i.e. the smallest
-- due_at, first, with a never-written row's -Inf sorting ahead of everything, so a brand-new
-- site is never starved behind a backlog of already-written ones). WITHIN the dirty tier,
-- round-robin RANK decides BEFORE age (A3) — every owner's rank-0 row sorts ahead of any owner's
-- rank-1 row regardless of how old that rank-1 row is, so one site with many dirty days cannot
-- monopolise a pass ahead of every other site's first dirty day; age is only the tiebreak within
-- one rank. THEN the closed tier, by `within` again. See buildDueList/sortRollupDueItems
-- (rollup_writer.go) for the implementation this describes, and
-- TestSortRollupDueItemsOrdersTiersThenOverdueThenRoundRobinThenClosed for the pinned contract.
--
-- dirty_since: set by anything that invalidates this site-day's rollups WITHOUT doing the
-- (expensive) rewrite itself — the conviction self-heal and reprocess.Trigger (page-rule edits,
-- newly learned dynamic parents) now ONLY set this column, never rewrite inline (see rollups.go
-- and internal/reprocess/reprocess.go). A row with dirty_since NOT NULL is due regardless of how
-- recently it was last computed, and is prioritised ahead of an ordinary closed-day rewrite.
--
-- The compare-and-clear on write (rollups.go, WriteRollupForDay) is what keeps a dirty mark that
-- arrives WHILE a write for that site-day is already in flight from being silently lost: the
-- write only clears dirty_since back to NULL if it is still the exact value the write observed
-- when it started, so a fresher mark survives the write that did not see it and the next pass
-- picks the row straight back up.
--
-- ══════════════════════════════════════════════════════════════════════════
-- 🔑 kind (PULSE-182 W/V/F lane contract, 01-10-2026): rollup_state is SHARED across every
--    registered rollup KIND, not only the dashboard — PRIMARY KEY (site_id, date, kind).
-- ══════════════════════════════════════════════════════════════════════════
-- 'dashboard' (this migration's own tables, internal/aggregator/rollups.go) is registered now;
-- 'visits' and 'funnels' register their own per-site-day writers at integration (own migrations
-- 208/209, own tables) but share THIS due-list/dirty-marking bookkeeping table rather than each
-- inventing their own — a page-rule edit or a conviction invalidates every kind's rollup for that
-- site-day at once, so one dirty-marking call site (reprocess.Trigger, the conviction self-heal)
-- fans out to every registered kind rather than each kind needing its own invalidation wiring.
-- DEFAULT 'dashboard' is only for a row inserted before this column existed anywhere — every
-- write path post-lane-contract always states its kind explicitly.
CREATE TABLE IF NOT EXISTS rollup_state (
    site_id      UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    date         DATE NOT NULL,
    kind         TEXT NOT NULL DEFAULT 'dashboard',
    computed_at  TIMESTAMPTZ,
    duration_ms  INT,
    dirty_since  TIMESTAMPTZ,
    PRIMARY KEY (site_id, date, kind)
);

-- The due-list's second source ("every row with dirty_since NOT NULL") scans this partial index
-- rather than the whole table — rollup_state is small (one row per site-day ever written, plus
-- whatever is currently dirty), but a full scan every ~45s is needless work a one-column partial
-- index avoids entirely once the dirty set is empty, which is the steady state.
CREATE INDEX IF NOT EXISTS idx_rollup_state_dirty
    ON rollup_state (dirty_since)
    WHERE dirty_since IS NOT NULL;

COMMENT ON TABLE rollup_state IS
    'Per-(site, site-local day) bookkeeping for the dashboard-rollups writer (RollupWriter, rollups.go): when it was last computed, how long that took, and whether something has invalidated it since (dirty_since) without triggering an inline rewrite. Replaces the removed in-memory per-site throttle — every writer instance derives its due-list from this table, so it survives a restart.';

CREATE TABLE IF NOT EXISTS dimension_daily (
    site_id                    UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    date                       DATE NOT NULL,
    dimension                  TEXT NOT NULL,
    parent                     TEXT NOT NULL DEFAULT '',
    value                      TEXT NOT NULL,
    pageviews                  BIGINT NOT NULL DEFAULT 0,
    visits                     BIGINT NOT NULL DEFAULT 0,
    bounce_visits              BIGINT NOT NULL DEFAULT 0,
    duration_sum               DOUBLE PRECISION NOT NULL DEFAULT 0,
    duration_measured_visits   BIGINT NOT NULL DEFAULT 0,
    visitors_day                BIGINT NOT NULL DEFAULT 0,
    visitors_hll                 hll,
    computed_at                  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (site_id, date, dimension, parent, value)
);

-- The writer's own per-day rewrite (and prune of values that disappeared that day) leads on
-- (site_id, date) — the PRIMARY KEY already serves it. The reader's shape is "every value of one
-- dimension across a date range" (a multi-day card), which this second index serves: it does NOT
-- include `date` last for range scans across many values, because the reader filters a RANGE of
-- dates for potentially thousands of values (e.g. every distinct page) and then groups by value —
-- (site_id, dimension, date) lets it seek straight to the dimension's rows for the range without
-- touching every other dimension's rows for the same days.
CREATE INDEX IF NOT EXISTS idx_dimension_daily_site_dim_date
    ON dimension_daily(site_id, dimension, date);

COMMENT ON TABLE dimension_daily IS
    'Site x site-local-day x dimension x parent x value rollup behind every unfiltered breakdown card. Same writer, same cycle, same self-heal as dashboard_daily. dimension is one of: page, entry_page, exit_page, referrer, channel, country, region, city, browser, os, device, screen_resolution, language, language_group, timezone, utm_source, utm_medium, utm_campaign, goal, campaign. parent is the geo parent (country, for region/city) or the campaign 5-tuple''s remaining four fields (\x1f-joined); '''' otherwise, never NULL. Metrics have the same numerator/denominator and HyperLogLog shape as dashboard_daily — see internal/aggregator/rollups.go for the exact per-dimension mapping against internal/database/stats.go''s live functions.';

-- ══════════════════════════════════════════════════════════════════════════
-- dashboard_hourly: the HOUR-interval time-series chart's rollup (PULSE-182 fix-round, reader
-- spec §4.2). Added alongside dashboard_daily/dimension_daily rather than in a later migration —
-- the writer addition is cheap (reader spec §4.2: one more GROUP BY over the SAME already-
-- materialised per-pageview row set rollup_visits reads, no second raw-events pass) and this
-- migration has shipped nowhere, so there is nothing to phase.
-- ══════════════════════════════════════════════════════════════════════════
-- 🔑 WHY A SEPARATE TABLE, NOT A FINER GRAIN OF dashboard_daily. The live "hour" branch of
-- GetTimeSeriesStats (internal/database/stats.go ~1434-1506) groups by (hour, session_id,
-- visit_no) — NOT (session_id, visit_no) alone — so a visit spanning an hour boundary
-- contributes ONE ROW PER HOUR IT TOUCHES, each computed from only that hour's own pageview rows
-- via the SAME VisitDurationExpr/VisitSignalExpr macros dashboard_daily's per-visit rows use. A
-- visit never spans two site-local DAYS (migration 207's own header comment), but routinely spans
-- two HOURS — so this is a genuinely different grain, not a narrower WHERE on the daily one.
--
-- `visits` here counts (hour, visit)-SLICES, not whole visits — a two-hour visit contributes 2 to
-- the sum of `visits` across its two hour rows, by design (it matches the live hour branch's own
-- COUNT(*) over session_hours, which the same slicing produces).
--
-- `visitors` is the EXACT COUNT(DISTINCT session_id) within the hour — matching the live hour
-- branch exactly (stats.go ~1465) — never an HLL sketch: hour bars are read and rendered
-- independently of one another and never unioned across hours or days for a cross-bucket dedup
-- the way a multi-day card's `visitors` needs to be, so there is no merge to make lossless.
--
-- Same site-local-day/timezone landmine as every other rollup here: `date` is the site's LOCAL
-- calendar day and `hour` is the site-local hour-of-day (0-23); a site timezone change re-buckets
-- history exactly like dashboard_daily/dimension_daily, and the EU DST fall-back day's two
-- occurrences of local 02:00-02:59 collapse into the SAME hour=2 row here, the same as the live
-- query's own DATE_TRUNC('hour', timestamp AT TIME ZONE tz) does — equivalence holds by
-- construction, not by special-casing the transition.
--
-- RETENTION: exempt from the raw-event retention purge, same as dashboard_daily/dimension_daily
-- (internal/retention has no job that touches any of the three) — rollups outlive the raw events
-- they were built from, by design (design doc §2).
CREATE TABLE IF NOT EXISTS dashboard_hourly (
    site_id                   UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    date                      DATE NOT NULL,
    hour                      SMALLINT NOT NULL,
    pageviews                 BIGINT NOT NULL DEFAULT 0,
    visits                    BIGINT NOT NULL DEFAULT 0,
    bounce_visits             BIGINT NOT NULL DEFAULT 0,
    duration_sum              DOUBLE PRECISION NOT NULL DEFAULT 0,
    duration_measured_visits  BIGINT NOT NULL DEFAULT 0,
    visitors                  BIGINT NOT NULL DEFAULT 0,
    computed_at               TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (site_id, date, hour)
);

COMMENT ON TABLE dashboard_hourly IS
    'Site x site-local-day x site-local-hour rollup behind the HOUR-interval time-series chart (reader spec §4.2). A visit spanning an hour boundary contributes one row PER HOUR it touches (unlike dashboard_daily, where a visit belongs to exactly one day) — visits here counts (hour,visit)-slices, not whole visits. visitors is an EXACT COUNT(DISTINCT session_id) per hour, never HLL: hour bars are read independently and never merged across buckets. Written in the SAME per-site-day transaction as dashboard_daily/dimension_daily, from the SAME already-materialised pageview row set — no second raw-events pass.';
