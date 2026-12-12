-- 224_legacy_aggregator_state.sql — PR-3 (L4, 04-10-2026-postgres-primary-disk-saturation.md §5/§6,
-- D3 approved): the legacy daily aggregator's own persisted due-list, mirroring rollup_state
-- (migration 207) in shape and in reason.
--
-- ══════════════════════════════════════════════════════════════════════════
-- WHY THIS EXISTS: THE 30-MINUTE CLOSED-DAY THROTTLE NEEDS A LAST-WRITE TIME
-- THAT SURVIVES A POD RESTART AND A LOCK HAND-OVER BETWEEN PODS.
-- ══════════════════════════════════════════════════════════════════════════
-- Before this, the legacy aggregator (internal/aggregator/aggregator.go) rewrote today,
-- yesterday and the day before on EVERY ~2-minute cycle, back to back — one of the two loops
-- the 04-10-2026 audit found saturating postgres-main's data volume (§2.2-§2.3: 5-9 MB/s of
-- temp-file spill, ~650 GB/day). D3 holds a closed day (yesterday, the day before, or an older
-- self-heal target) to the SAME 30-minute rule the dashboard-rollups writer already uses
-- (rollup_state.computed_at, migration 207) — but that rule is only as good as where "when was
-- this day last written" is remembered.
--
-- An in-memory map on the *Aggregator value would NOT survive what this estate actually does to
-- this process: a rolling deploy restarts both pods, and AggregatorDailyLockName's distributed
-- lock hands the cycle to whichever pod wins the next Acquire — which may not be the pod that
-- last computed a given site-day. A process-local throttle would silently reset to "never
-- written" on every restart or hand-over, rewriting every closed day on the first cycle after
-- one — not wrong, just not the throttle D3 asked for. A table, read by whichever pod holds the
-- lock this cycle, is what makes the schedule survive both.
--
-- Deliberately NOT shaped like rollup_state: no `kind` (the legacy aggregator writes exactly one
-- thing, daily_stats + page_daily together, in that order — see aggregateSite), no `dirty_since`
-- (a closed day that needs healing NOW is derived fresh every cycle from cerberus_decisions via
-- convictionChangedSpans/buildJobs, carried on the job itself as isHeal, not persisted — the
-- self-heal's own 48h lookback already re-derives it every cycle, so there is nothing a second
-- persisted flag would add), no `duration_ms` (today has no throttle to size against duration;
-- it is unconditionally due every cycle, exactly as before this change).
--
-- computed_at: set ONLY on a FULLY successful aggregateSite call (daily_stats AND page_daily both
-- written) — a partial failure must not look like a fresh write, or the next cycle's throttle
-- would wait 30 minutes to retry a day that never actually finished. A NULL/missing row means
-- "never written" and is always due, matching rollup_state's own convention. Its VALUE is the
-- write's read start (the database clock inside the daily_stats transaction, before the first
-- events read), so a conviction committed during the pipeline still compares as newer.

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS legacy_aggregator_state (
    site_id      UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    date         DATE NOT NULL,
    computed_at  TIMESTAMPTZ,
    PRIMARY KEY (site_id, date)
);

COMMENT ON TABLE legacy_aggregator_state IS
    'Per-(site, site-local day) last-successful-write time for the legacy daily aggregator (aggregateSite, internal/aggregator/aggregator.go). Read by every cycle to decide whether a CLOSED day (not today) is due for rewrite under the 30-minute throttle (PR-3, L4) — survives pod restarts and lock hand-over, unlike an in-memory map. computed_at is the write''s READ START (the database clock before its first events read), not its end. Today is unconditionally due regardless of this table; a self-heal day (isHeal, from cerberus_decisions within the 48h lookback) is due only while a covering decision''s decided_at plus the commit-race margin is not yet older than computed_at, otherwise it follows the closed-day rule (plus a per-day jitter).';
