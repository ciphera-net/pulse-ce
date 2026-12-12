-- 323_uptime_five_places.sql: checks from five places (the Uptime module's phase 4, ruling R40 of 09-12-2026;
-- the design in an internal note, "Phase 4's design, updated for R40").
--
-- Migrations 306 and 320 knew three places: gva Geneva (the cluster's checker), fra Frankfurt and iad Virginia (workers
-- outside the cluster). London (lon) and Singapore (sin) join them as two more workers. Only the lists of known places
-- change; how many places one check may name is the plan's limit, which the API enforces (three on Business).
--
-- Each check below scans its table under the ALTER's lock. uptime_checks is the only large one: about 238,000 rows
-- (60 MB) on production, measured 09-12-2026, a scan well under a second, so the check is validated in place rather
-- than added NOT VALID (a migration runs in one transaction, which would hold the lock through a VALIDATE anyway).
SET lock_timeout = '5s';

ALTER TABLE uptime_monitors DROP CONSTRAINT IF EXISTS uptime_monitors_places_check;
ALTER TABLE uptime_monitors ADD CONSTRAINT uptime_monitors_places_check
    CHECK (cardinality(places) >= 1 AND places <@ ARRAY['gva', 'fra', 'lon', 'iad', 'sin']::TEXT[]);

ALTER TABLE uptime_checks DROP CONSTRAINT IF EXISTS uptime_checks_place_check;
ALTER TABLE uptime_checks ADD CONSTRAINT uptime_checks_place_check CHECK (place IN ('gva', 'fra', 'lon', 'iad', 'sin'));

-- 320 declared these two inline, so Postgres named them <table>_<column>_check.
ALTER TABLE uptime_monitor_places DROP CONSTRAINT IF EXISTS uptime_monitor_places_place_check;
ALTER TABLE uptime_monitor_places ADD CONSTRAINT uptime_monitor_places_place_check
    CHECK (place IN ('gva', 'fra', 'lon', 'iad', 'sin'));

ALTER TABLE uptime_place_results DROP CONSTRAINT IF EXISTS uptime_place_results_place_check;
ALTER TABLE uptime_place_results ADD CONSTRAINT uptime_place_results_place_check
    CHECK (place IN ('fra', 'lon', 'iad', 'sin'));
