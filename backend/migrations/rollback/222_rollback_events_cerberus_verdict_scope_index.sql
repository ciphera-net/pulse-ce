-- Rollback 222: drop idx_events_cerberus_verdict_site_session.
--
-- Safe and boring: an index is a performance artefact, not a correctness one. Dropping it returns
-- GetReconcilableMarkedSessions's anchor LATERAL to a sequential/bitmap probe of each candidate's
-- marked events without a covering index — the sweep still returns the same rows, just slower
-- (back toward the fleet-wide-Append cost this migration's header measures, since the planner can
-- then only serve the probe from migration 124b's single-column idx_events_cerberus_verdict).
--
-- Do this if a partition's build is holding a lock too long, or the per-partition build
-- (migrations/manual/222_events_cerberus_verdict_scope_index.psql) needs to be redone from
-- scratch.

DROP INDEX IF EXISTS idx_events_cerberus_verdict_site_session;
