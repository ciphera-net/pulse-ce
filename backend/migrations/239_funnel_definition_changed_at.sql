-- 239_funnel_definition_changed_at.sql — when a saved funnel's definition (its steps) last changed.
--
-- funnel_daily (migration 209) is written per (site, site-local day) by the funnels rollup writer,
-- and the saved-funnel readers serve a closed day from it once rollup_state confirms the day for
-- kind 'funnels'. That confirmation is per SITE-day, not per funnel. Two consequences, both silent:
--   - a funnel CREATED after a day was stored has no row for that day, and the day still reads as
--     confirmed: its saved view showed 0 for every such day while its live preview showed the real
--     numbers;
--   - a funnel whose steps were EDITED kept the numbers its old steps produced on every stored day
--     outside the writer's three-day window.
-- The readers now serve a stored day for a funnel only when the day's rollup_state write landed at
-- or after this column (internal/database/funnels_rollup_read.go); an older day is computed live
-- until the rewrite that CreateFunnel/UpdateFunnel now request (they mark the site's 'funnels'
-- rollup days dirty in the same transaction) has reached it.
--
-- Existing funnels take their updated_at: the latest instant their steps can have changed (a rename
-- also bumps it, which errs on the side of reading live). Measured on production 10-10-2026: every
-- stored day was computed after every funnel's updated_at, so this changes no answer on deploy.
--
-- funnels is a small table (12 rows in production) referenced by funnel_daily; ADD COLUMN takes
-- ACCESS EXCLUSIVE on funnels alone, bounded by the lock timeout below. Re-runnable.
SET LOCAL lock_timeout = '5s';

ALTER TABLE funnels ADD COLUMN IF NOT EXISTS definition_changed_at TIMESTAMPTZ;
UPDATE funnels SET definition_changed_at = updated_at WHERE definition_changed_at IS NULL;
ALTER TABLE funnels ALTER COLUMN definition_changed_at SET DEFAULT NOW();
ALTER TABLE funnels ALTER COLUMN definition_changed_at SET NOT NULL;

COMMENT ON COLUMN funnels.definition_changed_at IS
    'When the funnel''s steps were created or last changed. A stored funnel_daily day is served for this funnel only if rollup_state (kind funnels) computed it at or after this instant; an older day is computed live until rewritten.';
