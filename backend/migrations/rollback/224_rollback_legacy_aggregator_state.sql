-- Rollback for 224_legacy_aggregator_state.sql.
--
-- Safe to drop at any time: it is a derived due-list, not source data. Dropping it simply makes
-- every closed day look "never written" on the next cycle (one extra rewrite per site-day, not
-- a correctness issue) until the table exists again.
DROP TABLE IF EXISTS legacy_aggregator_state;
