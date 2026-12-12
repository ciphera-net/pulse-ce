-- Rollback of 313_uptime_heartbeat.sql: drops the heartbeat's token and ping time. Roll back the code that reads and
-- writes them first (the monitor's one column list, the ping route, the heartbeat run), or its statements will error.
-- Heartbeat checks lose what they are: delete them first (DELETE FROM uptime_monitors WHERE kind = 'heartbeat').

SET LOCAL lock_timeout = '5s';

ALTER TABLE uptime_monitors DROP CONSTRAINT IF EXISTS uptime_monitors_heartbeat_check;
DROP INDEX IF EXISTS uq_uptime_monitors_heartbeat_token;
ALTER TABLE uptime_monitors
    DROP COLUMN IF EXISTS last_ping_at,
    DROP COLUMN IF EXISTS heartbeat_token;
