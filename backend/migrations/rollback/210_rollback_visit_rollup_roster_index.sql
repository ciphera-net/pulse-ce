-- * ============================================================================
-- * ROLLBACK: Drop idx_visit_rollup_site_date_vkey (migration 210, PULSE-182 Lane V follow-up)
-- * ============================================================================
-- * USE CASE: Run manually if the roster index needs to come back out — e.g. it is
-- *           superseded by a differently-shaped index, or the lane's fix is reverted
-- *           without reverting migration 208's table itself. NOT auto-applied by the
-- *           migration runner.
-- *
-- * This does NOT touch idx_visit_rollup_vkey or visit_rollup itself — see
-- *   migrations/rollback/208_rollback_visit_rollup.sql for the table's own rollback.
-- *
-- * USAGE:
-- *   psql -d your_database -f migrations/rollback/210_rollback_visit_rollup_roster_index.sql
-- * ============================================================================

BEGIN;

DROP INDEX IF EXISTS idx_visit_rollup_site_date_vkey;

COMMIT;
