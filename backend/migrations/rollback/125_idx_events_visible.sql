-- Rollback 125: drop the visible-events index.
--
-- Safe and boring: an index is a performance artefact, not a correctness one. Dropping it makes
-- dashboard queries scan more and changes no answer. Do this if the build is holding a lock too
-- long or the planner is choosing it badly; there is nothing to lose but the plan.

DROP INDEX IF EXISTS idx_events_visible;
