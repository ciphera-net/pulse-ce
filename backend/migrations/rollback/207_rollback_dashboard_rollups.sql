-- * ============================================================================
-- * ROLLBACK: Revert the dashboard rollups (migration 207, PULSE-182)
-- * ============================================================================
-- * USE CASE: Run manually if dashboard_daily/dimension_daily/rollup_state need to be
-- *           removed — e.g. the writer is reverted and the tables are to be dropped
-- *           rather than left stale. NOT auto-applied by the migration runner.
-- *
-- * This does NOT touch daily_stats or page_daily — migration 207 added three NEW
-- * tables beside them and changed nothing about either.
-- *
-- * The `hll` extension is left installed even though nothing else in this schema
-- * uses it: dropping an extension a table still references fails loudly anyway,
-- * and leaving it costs nothing, so the DROP EXTENSION step is commented out
-- * rather than ordered ahead of the DROP TABLEs it would otherwise depend on —
-- * uncomment it deliberately if the extension itself needs to go.
-- *
-- * USAGE:
-- *   psql -d your_database -f migrations/rollback/207_rollback_dashboard_rollups.sql
-- * ============================================================================

BEGIN;

DROP INDEX IF EXISTS idx_dimension_daily_site_dim_date;
DROP INDEX IF EXISTS idx_rollup_state_dirty;
DROP TABLE IF EXISTS dimension_daily;
DROP TABLE IF EXISTS dashboard_hourly;
DROP TABLE IF EXISTS dashboard_daily;
DROP TABLE IF EXISTS rollup_state;

-- DROP EXTENSION IF EXISTS hll;

COMMIT;
