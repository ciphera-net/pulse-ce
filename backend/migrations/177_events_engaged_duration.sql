-- * engaged_duration: seconds a person was ON the page — the document visible AND the visitor
-- * active within the tracker's idle window — accumulated client-side in bounded ticks by
-- * script v1.2.0 (04-09-2026). A sleeping laptop, a frozen background tab or a tab left open
-- * overnight can add at most one tick, never an hour.
-- *
-- * It is a NEW column, deliberately: `duration` stays what it always was (wall-clock seconds
-- * since load, which counted sleep, closed lids and abandoned tabs — see
-- * an internal note) and `visible_duration` stays visible
-- * time. Both keep being written: Cerberus reads `duration IS DISTINCT FROM visible_duration`
-- * as a humanity signal and the wall-clock is forensic. The product metric ("Visit
-- * duration") reads THIS column and falls back to a bounded legacy approximation when it is
-- * NULL — see database.PageTimeExpr.
-- *
-- * NULL is an instrument boundary, not a missing measurement: a row written by a script older
-- * than v1.2.0 can never carry it, and no backfill is possible (the old script never measured
-- * it). Same discipline as visitor_id (163) and ja4_class (133): measure coverage from the
-- * rollout timestamp, never from now() - interval.

ALTER TABLE events ADD COLUMN IF NOT EXISTS engaged_duration DOUBLE PRECISION;
ALTER TABLE quarantined_events ADD COLUMN IF NOT EXISTS engaged_duration DOUBLE PRECISION;

COMMENT ON COLUMN events.engaged_duration IS
  'Seconds the page was visible and the visitor active (script >= v1.2.0). NULL = written by an older script; readers fall back to LEAST(duration, visible_duration, 1800).';
COMMENT ON COLUMN quarantined_events.engaged_duration IS
  'Mirror of events.engaged_duration; carried across quarantine and restore.';
