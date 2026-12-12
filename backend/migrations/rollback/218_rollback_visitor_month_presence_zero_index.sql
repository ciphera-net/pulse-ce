-- Rollback for 218_visitor_month_presence_zero_index.sql (PULSE-206).
--
-- Drops the partial index of zero rows. PurgeZeroVisitorMonthPresence keeps working without it,
-- at the cost the migration's header measures: every daily pass reads each site's whole
-- presence volume to find its zero rows. Nothing else reads this index. On production prefer
-- `DROP INDEX CONCURRENTLY IF EXISTS idx_visitor_month_presence_zero;` from psql (outside a
-- transaction); the plain form below takes an ACCESS EXCLUSIVE lock for the (short) drop.

DROP INDEX IF EXISTS idx_visitor_month_presence_zero;
