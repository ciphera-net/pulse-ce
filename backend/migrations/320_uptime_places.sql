-- 320_uptime_places.sql: checks from more than one place (the Uptime module's phase 4; the design in
-- an internal note, "Phase 4's design").
--
-- A check runs from the places it names (migration 306: gva Geneva, the cluster's checker; fra Frankfurt and iad
-- Virginia, workers outside the cluster). Each place confirms its own result, and the check's status is what the places
-- that answered agree on (internal/uptime/places.go).
--
-- uptime_checks.place: where a check was made. Every row before this is Geneva's, which it was.
--
-- uptime_monitor_places: one row a check and place that has run it. claimed_at is when a worker last took the check
-- (the place's schedule: due again an interval later); answered_at is when that place last answered, which decides
-- whether it counts (a place silent for three intervals leaves the count, so a stopped worker never hides an outage);
-- settled is the place's own confirmed status (three of the same in a row, one up at once).
--
-- uptime_place_results: a worker's results, held until the cluster's checker records them in its next tick (every
-- decision is made there, under its lock, by the same code as Geneva's own checks). Rows live seconds.
SET lock_timeout = '5s';

ALTER TABLE uptime_checks ADD COLUMN IF NOT EXISTS place TEXT NOT NULL DEFAULT 'gva';
ALTER TABLE uptime_checks DROP CONSTRAINT IF EXISTS uptime_checks_place_check;
ALTER TABLE uptime_checks ADD CONSTRAINT uptime_checks_place_check CHECK (place IN ('gva', 'fra', 'iad'));

CREATE TABLE IF NOT EXISTS uptime_monitor_places (
    monitor_id  UUID NOT NULL REFERENCES uptime_monitors(id) ON DELETE CASCADE,
    place       TEXT NOT NULL CHECK (place IN ('gva', 'fra', 'iad')),
    claimed_at  TIMESTAMPTZ,
    answered_at TIMESTAMPTZ,
    settled     TEXT CHECK (settled IN ('up', 'down', 'degraded', 'inconclusive')),
    PRIMARY KEY (monitor_id, place)
);

CREATE TABLE IF NOT EXISTS uptime_place_results (
    id               BIGSERIAL PRIMARY KEY,
    monitor_id       UUID NOT NULL REFERENCES uptime_monitors(id) ON DELETE CASCADE,
    place            TEXT NOT NULL CHECK (place IN ('fra', 'iad')),
    checked_at       TIMESTAMPTZ NOT NULL,
    status           TEXT NOT NULL CHECK (status IN ('up', 'down', 'inconclusive')),
    response_time_ms INT CHECK (response_time_ms >= 0),
    status_code      INT CHECK (status_code BETWEEN 100 AND 599),
    error_message    TEXT CHECK (char_length(error_message) <= 1000),
    seen             JSONB CHECK (seen IS NULL OR jsonb_typeof(seen) = 'object'),
    staged_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_uptime_place_results_checked ON uptime_place_results (checked_at, id);
