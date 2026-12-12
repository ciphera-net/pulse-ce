-- * ============================================================================
-- * ROLLBACK: Drop visitor_month_presence (migration 214, PULSE-182 Lane V round 3)
-- * ============================================================================
-- * USE CASE: Run manually if the presence-based pager total needs to come back out — e.g.
-- *           ListVisitors' total reader reverts to the GROUP BY it replaces. NOT auto-applied
-- *           by the migration runner.
-- *
-- * The table is written only by internal/aggregator's writeVisitsDay (alongside visit_rollup)
-- * and read only by internal/database's visitor-total reader — dropping it does not touch
-- * visit_rollup or any other rollup table.
-- *
-- * USAGE:
-- *   psql -d your_database -f migrations/rollback/214_rollback_visitor_month_presence.sql
-- * ============================================================================

BEGIN;

DROP TABLE IF EXISTS visitor_presence_days;
DROP TABLE IF EXISTS visitor_month_presence;

COMMIT;
