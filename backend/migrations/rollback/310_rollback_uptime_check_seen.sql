-- Rollback of 310_uptime_check_seen.sql: drops what the checker saw. Roll back the code that writes and reads it
-- first (database InsertUptimeCheck's seen argument, GetUptimeCheckSeen, the seen route), or its statements will
-- error. The checks themselves stay; only their steps and raw answers go.

SET LOCAL lock_timeout = '5s';

DROP TABLE IF EXISTS uptime_check_seen;
