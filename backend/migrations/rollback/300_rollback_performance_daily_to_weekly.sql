-- Rollback of 300_performance_daily_to_weekly.sql: nothing to undo in the schema. The migration moved the daily rows to
-- weekly and kept no list of them; a site that must run daily again is set back by hand (the rows moved on 07-12-2026
-- are named in an internal note).

SELECT 1;
