-- Rollback for 164_daily_stats_visits.sql.
-- Safe: the column is additive and every consumer treats NULL as "no ratio".
-- Dropping it returns "Pages / visit" to dividing by people, which is the defect
-- the column was added to fix.

ALTER TABLE daily_stats DROP COLUMN IF EXISTS visits;
