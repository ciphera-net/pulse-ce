-- 300_performance_daily_to_weekly.sql: performance checks run weekly or monthly; the daily ones move to weekly
-- (07-12-2026).
--
-- Monitoring on by default (plan 02-12-2026, ruling R4): daily is no longer a frequency a team can choose once the
-- monitoring-on-by-default flag is on for every team, and the sites still checked daily move to weekly at that release
-- (9 enabled rows on 07-12-2026). `next_check_at` is kept, as UpsertPerformanceConfig keeps it on a frequency change, so
-- each moved site keeps its next check and runs weekly from there.
--
-- LOCK: an UPDATE of a few rows of a small table; row locks only, bounded below.
--
-- ROLLBACK: rollback/300_rollback_performance_daily_to_weekly.sql (a data move: it records nothing to restore).

SET LOCAL lock_timeout = '5s';

UPDATE performance_config
   SET frequency = 'weekly'
 WHERE frequency = 'daily';
