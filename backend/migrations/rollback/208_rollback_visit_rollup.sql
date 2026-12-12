-- * ============================================================================
-- * ROLLBACK: Revert the visit_rollup table (migration 208, PULSE-182 Lane V)
-- * ============================================================================
-- * USE CASE: Run manually if visit_rollup needs to be removed — e.g. the Visitors
-- *           rollup reader is reverted and the table is to be dropped rather than
-- *           left stale. NOT auto-applied by the migration runner.
-- *
-- * This does NOT touch dashboard_daily/dimension_daily/rollup_state (migration 207) —
-- * visit_rollup is a separate table with its own, deliberately different, population.
-- *
-- * USAGE:
-- *   psql -d your_database -f migrations/rollback/208_rollback_visit_rollup.sql
-- * ============================================================================

BEGIN;

DROP INDEX IF EXISTS idx_visit_rollup_vkey;
DROP TABLE IF EXISTS visit_rollup;

COMMIT;
