-- Rollback of 315_uptime_maintenance_windows.sql: drops planned work. Roll back the code that reads and writes it first
-- (the maintenance routes, the checker's window test). Checks kept as 'maintenance' stay: they count neither way under
-- the code before it too (availability reads only up and down), and an UPDATE can give them back their raw status.

SET LOCAL lock_timeout = '5s';

DROP TABLE IF EXISTS uptime_maintenance_window_monitors;
DROP TABLE IF EXISTS uptime_maintenance_windows;
