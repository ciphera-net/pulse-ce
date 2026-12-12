-- * ============================================================================
-- * ROLLBACK: Drop dimension_daily's page-timing columns (migration 213, PULSE-182
-- *           pages-table lane)
-- * ============================================================================
-- * USE CASE: Run manually if the pages-table rollup columns need to come back out —
-- *           e.g. the writer change (internal/aggregator/rollups.go) is reverted
-- *           without reverting dimension_daily itself. NOT auto-applied by the
-- *           migration runner.
-- *
-- * Safe on a live table for the same reason the ADD was: DROP COLUMN on Postgres is
-- * also metadata-only (the column's storage is reclaimed lazily on next VACUUM, not
-- * at DROP time) — an ACCESS EXCLUSIVE lock held for milliseconds, not proportional
-- * to table size. GetPagesTable's rollup path degrades gracefully: its own
-- * freshness gate (migration 213's header) already treats a NULL page_time_count as
-- * "not yet known" and falls back to the raw path, and a dropped column reads back
-- * as a query error instead — so this rollback must ship TOGETHER with reverting the
-- * reader code that selects these columns (internal/database/rollup_pages_table.go),
-- * never on its own against a live pulse-backend binary.
-- *
-- * USAGE:
-- *   psql -d your_database -f migrations/rollback/213_rollback_dimension_daily_page_timing.sql
-- * ============================================================================

BEGIN;

DROP INDEX IF EXISTS idx_dimension_daily_site_dim_value_date;

ALTER TABLE dimension_daily
    DROP COLUMN IF EXISTS page_time_sum,
    DROP COLUMN IF EXISTS page_time_count,
    DROP COLUMN IF EXISTS scroll_depth_sum,
    DROP COLUMN IF EXISTS scroll_depth_count;

COMMIT;
