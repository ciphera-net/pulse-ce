-- 225_journey_day_state.sql — pulse-backend#992 (PULSE-284): per (site, day) completion record for
-- the Journeys forward aggregator, so a day that is only PARTLY written is distinguishable from one
-- that is actually finished.
--
-- WHY. internal/journeys.FlowAggregator used to resume from MAX(flow_date) in session_flows
-- (database.GetLastFlowDate) — a column that reflects whatever got WRITTEN, not whatever got
-- FINISHED. processDay's two writes (session_flows, then path_transitions) ran as separate
-- auto-committing calls, each itself batched in groups of 500 with no enclosing transaction, under
-- a 12-second budget (SlowQueryTimeout) regardless of the worker's real 5-minute job budget.
-- Measured in production 04-10-2026 20:42 UTC: a site with ~215k sessions/day hit the 12s wall
-- after 80,000 session_flows rows had already auto-committed; path_transitions was never written
-- for that day. Because GetLastFlowDate only sees "a row exists for this date", the next cycle
-- started at the FOLLOWING day and never came back — the day stayed partial forever, growing about
-- 13%/day as late sessions for that date keep arriving.
--
-- This migration, together with the atomic database.CommitFlowDay the binary now uses, changes the
-- forward aggregator's resume point from "a row for this date exists" to "this date's row carries a
-- completed_at" — written in the SAME transaction as the flows and transitions it covers, so it can
-- never be true of a half-written day. database.ReplaceFlowDay (the page-rule rebuild path,
-- PULSE-131) keeps it in step too: it refreshes the marker on a non-empty rebuilt day and clears it
-- on one recomputed down to zero sessions.
--
-- BACKFILL. Every (site_id, flow_date) pair already in session_flows gets a completion row EXCEPT:
--
--   1. each site's OWN latest flow_date — that day is exactly the one a timed-out legacy run could
--      have left partial moments before this migration runs, and whose completeness this migration
--      cannot know — so the first run after deploy reprocesses that one day; and
--
--   2. 🔴 any OTHER (non-latest) day that already shows the documented shape of a partial write:
--      at least one multi-page session_flows row (page_sequence longer than 1 — i.e. a session that
--      MUST have produced at least one transition) but ZERO path_transitions rows for that
--      (site_id, flow_date). A naive "not latest ⇒ complete" predicate is WRONG here: the old
--      pre-atomic aggregator resumed from MAX(flow_date)+1 (database.GetLastFlowDate), so a day
--      that got stuck stopped being the site's latest within ONE hourly cycle — by the time this
--      migration ever runs (hours or days after deploy), the exact day the 04-10-2026 20:42 UTC
--      incident left partial is an INTERIOR day, not the latest, and a predicate that only excludes
--      the latest would mark it complete FOREVER, defeating the fix this migration exists to ship.
--      This is a heuristic, not a certainty — a real day where every session is genuinely
--      single-page legitimately has zero transitions too — but it only ever makes the backfill
--      LEAVE a day unmarked (so the ordinary gap-detection path re-examines it and CommitFlowDay's
--      delete-then-insert makes that re-examination exact), never mark one complete that is not;
--      the failure mode of being wrong is a harmless extra reprocess, not a silently frozen day.
--
-- database.CommitFlowDay's delete-then-insert (PULSE-284 round 2) makes reprocessing either kind of
-- excluded day exact even if it already held rows. A site with only one flow_date ever gets no
-- backfilled row at all (that one date IS its latest). `sessions` is the row's own COUNT(*) in
-- session_flows — what CommitFlowDay would have recorded had it written that day.
--
-- The backfill is set-based: one GROUP BY over session_flows keyed by (site_id, flow_date) for the
-- per-day session count, one MAX(flow_date) OVER (PARTITION BY site_id) window function on the
-- grouped result for each site's latest day, and one correlated NOT EXISTS against path_transitions
-- — together with a scalar subquery against session_flows for the "any multi-page row" check — for
-- the partial-write signal. No per-site loop. Measured (wall clock, this migration run whole)
-- against a fixture of 2 sites / 223,500 session_flows rows across 30 days (all single-page, so the
-- partial-write check never excludes anything beyond each site's latest day in this fixture): 78ms,
-- 58 rows inserted (29 days each for 2 sites: 30 days minus each site's latest), 2 rows correctly
-- excluded as each site's latest day. Cost scales with session_flows' and path_transitions' total
-- row counts, not with events, so this stays a one-time, sub-second-to-low-seconds cost even at a
-- much larger table. See an internal note
--
-- LOCK: a new table. Its foreign key takes a brief SHARE ROW EXCLUSIVE on sites (as 214's and
-- 217's tables do), which waits only for in-flight writes to sites; lock_timeout bounds it.
--
-- ROLLBACK: rollback/225_rollback_journey_day_state.sql drops the table, and only together with
-- reverting the binary: the forward aggregator, ReplaceFlowDay/RebuildRange and run()'s resume and
-- gap-detection logic all read and write it on every pass and fail without it.

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS journey_day_state (
    site_id      UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    day          DATE NOT NULL,
    completed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    sessions     INT NOT NULL,
    PRIMARY KEY (site_id, day)
);

COMMENT ON TABLE journey_day_state IS
    'One row per (site, day) the Journeys forward aggregator (or a rebuild) has FULLY committed — session_flows, path_transitions and this row, all in one transaction. A date missing here, even one with session_flows rows, is not finished.';

WITH day_sessions AS (
    SELECT site_id,
           flow_date,
           COUNT(*) AS sessions,
           MAX(flow_date) OVER (PARTITION BY site_id) AS latest_date
      FROM session_flows
     GROUP BY site_id, flow_date
)
INSERT INTO journey_day_state (site_id, day, completed_at, sessions)
SELECT ds.site_id, ds.flow_date, NOW(), ds.sessions
  FROM day_sessions ds
 WHERE ds.flow_date <> ds.latest_date
   -- * Partial-write signal: a multi-page session_flows row exists for this (site, day) — so at
   -- * least one path_transitions row MUST exist if the day finished writing both tables — but
   -- * path_transitions is empty for it. See this file's header comment, point 2.
   AND NOT (
         EXISTS (
           SELECT 1 FROM session_flows sf
            WHERE sf.site_id = ds.site_id AND sf.flow_date = ds.flow_date
              AND jsonb_array_length(sf.page_sequence) > 1
         )
         AND NOT EXISTS (
           SELECT 1 FROM path_transitions pt
            WHERE pt.site_id = ds.site_id AND pt.transition_date = ds.flow_date
         )
       )
ON CONFLICT (site_id, day) DO NOTHING;
