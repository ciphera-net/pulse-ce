-- Rollback of 291_funnel_visits.sql: every funnel counts every visit again. The stored conditions are dropped with the
-- column (a funnel that had some keeps its steps; its counts and its funnel_daily days change on the next rewrite).
SET LOCAL lock_timeout = '5s';

ALTER TABLE funnels DROP COLUMN IF EXISTS visits;
