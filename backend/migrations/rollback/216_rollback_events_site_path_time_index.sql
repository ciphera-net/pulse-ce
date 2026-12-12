-- Rollback 216: drop the funnel/path-lookup index.
--
-- Safe and boring: an index is a performance artefact, not a correctness one. Dropping it makes
-- page-type funnel step matches (and getExitPagesForStep's identical matching_events filter)
-- fall back to the existing (site_id, timestamp, session_id, path) shape and scan more; it
-- changes no answer. Do this if a partition's build is holding a lock too long, the planner is
-- choosing it badly, or the per-partition build (migrations/manual/216_events_site_path_time_index.psql) needs to
-- be redone from scratch.

DROP INDEX IF EXISTS idx_events_site_path_time;
