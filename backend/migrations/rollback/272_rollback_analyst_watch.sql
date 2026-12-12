-- Rollback for 272_analyst_watch.sql. Drops the Analyst watcher's verdicts, episodes and resets. Only with the binary
-- reverted first (the watcher job writes all three). To stop the watcher, engage its kill switch in Unleash instead
-- (analyst-watch-disabled, or customer-email-disabled for every sending job), or unset ANALYST_WATCH_NOT_BEFORE: every
-- table stays intact, and a later pass starts from the same history.
--
-- USAGE (manual, never applied by cmd/migrate):
--   psql -d your_database -f migrations/rollback/272_rollback_analyst_watch.sql
SET lock_timeout = '5s';

DROP TABLE IF EXISTS analyst_watch_resets;
DROP TABLE IF EXISTS analyst_watch_episodes;
DROP TABLE IF EXISTS analyst_watch_verdicts;
