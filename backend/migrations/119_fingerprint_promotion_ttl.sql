-- Cerberus: give a fingerprint quarantine verdict an expiry, so it cannot outlive its evidence.
--
-- The problem it fixes: once a fingerprint is promoted to action='quarantine', the enforcement
-- sweep MOVES the very sessions that justified the promotion out of `events`. The next rollup
-- therefore recomputes from a table that no longer contains the evidence, the row's counts
-- freeze, and the verdict persists indefinitely — while every new session under that coarse
-- hash keeps refreshing last_seen, pushing the retention purge out so the row never expires
-- either. A verdict that can never be re-tested and never ages out is not a detection, it is a
-- permanent sentence on a hash that thousands of real devices can share.
--
-- promoted_at lets the sweep expire a verdict after a fixed period and force it to be re-earned
-- from fresh traffic. A still-active bot re-promotes within a handful of sessions; a fingerprint
-- that was wrong, or whose bot has moved on, simply returns to monitor.

ALTER TABLE fingerprint_reputation ADD COLUMN IF NOT EXISTS promoted_at TIMESTAMPTZ;

-- Existing quarantined rows get a promoted_at so they are subject to the same expiry rather
-- than being grandfathered as immortal.
UPDATE fingerprint_reputation SET promoted_at = COALESCE(updated_at, NOW())
WHERE action = 'quarantine' AND promoted_at IS NULL;
