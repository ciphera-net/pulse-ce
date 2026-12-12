-- * ============================================================================
-- * ROLLBACK: Revert the funnel_daily table (migration 209, PULSE-182 Lane F)
-- * ============================================================================
-- * USE CASE: Run manually if funnel_daily needs to be removed — e.g. the funnels
-- *           rollup reader is reverted and the table is to be dropped rather than
-- *           left stale. NOT auto-applied by the migration runner.
-- *
-- * This does NOT touch dashboard_daily/dimension_daily/rollup_state (migration 207)
-- * or visit_rollup (migration 208). funnel_daily has no secondary index beyond its
-- * primary key, so dropping the table removes everything 209 created.
-- *
-- * USAGE:
-- *   psql -d your_database -f migrations/rollback/209_rollback_funnel_daily.sql
-- * ============================================================================

BEGIN;

DROP TABLE IF EXISTS funnel_daily;

COMMIT;
