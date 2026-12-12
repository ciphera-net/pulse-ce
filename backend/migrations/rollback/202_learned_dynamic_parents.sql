-- Rollback for 202_learned_dynamic_parents.sql.
--
-- Run by hand with psql; cmd/migrate has no down command (see
-- migrations/rollback/README convention). Dropping the column makes every
-- site forget what it has learned — the next path-cardinality job run
-- re-learns from the last 30 days of pageviews rather than history being
-- lost outright, but any parent whose 30-day window has already rolled past
-- its qualifying traffic will NOT be relearned automatically. Accompany this
-- with reverting the application code that reads
-- sites.learned_dynamic_parents (siteColumns/scanSiteRow are a lockstep
-- pair and will fail to scan otherwise).

ALTER TABLE sites DROP COLUMN IF EXISTS learned_dynamic_parents;
