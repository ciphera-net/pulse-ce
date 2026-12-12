-- Rollback of 311_uptime_port_and_dns.sql: drops the check that a port and a DNS check hold their settings. The rows
-- stay as they are. To stop the checker running these kinds, roll back the code first (database UptimeRunnableKinds
-- without port and dns), or delete those rows (DELETE FROM uptime_monitors WHERE kind IN ('port', 'dns')).

SET LOCAL lock_timeout = '5s';

ALTER TABLE uptime_monitors DROP CONSTRAINT IF EXISTS uptime_monitors_net_check;
