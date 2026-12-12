-- Rollback of 306_uptime_check_kinds.sql: drops kind, config and places. The code that reads and writes them (the
-- monitor columns in internal/database/uptime.go, the add, change and delete routes) must be rolled back first or its
-- statements will error. Every check that is not a page check loses what it was: delete those rows first
-- (DELETE FROM uptime_monitors WHERE kind <> 'page'), or the checker would run them as page checks.

SET LOCAL lock_timeout = '5s';

ALTER TABLE uptime_monitors DROP CONSTRAINT IF EXISTS uptime_monitors_config_check;
ALTER TABLE uptime_monitors DROP CONSTRAINT IF EXISTS uptime_monitors_places_check;
ALTER TABLE uptime_monitors DROP CONSTRAINT IF EXISTS uptime_monitors_kind_check;
ALTER TABLE uptime_monitors
    DROP COLUMN IF EXISTS places,
    DROP COLUMN IF EXISTS config,
    DROP COLUMN IF EXISTS kind;
