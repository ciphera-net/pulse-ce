-- Rollback 220: drop the live-window variable-range index.
--
-- Safe and boring: an index is a performance/estimation artefact, not a correctness one.
-- Dropping it returns every `timestamp` range predicate to the pre-220 behaviour — the
-- planner can only estimate from the histogram it last ANALYZEd, so a window newer than the
-- last ANALYZE will again be misestimated whenever it lies above the recorded maximum. It
-- changes no answer, only how well the planner picks a strategy for live/recent-window queries
-- (GetEntryPages, GetExitPages, and any other buildDashboard query reading a recent window).
--
-- Do this if a partition's build is holding a lock too long, or the per-partition build
-- (migrations/manual/220_events_timestamp_variable_range_index.psql) needs to be redone from
-- scratch.

DROP INDEX IF EXISTS idx_events_timestamp_variable_range;
