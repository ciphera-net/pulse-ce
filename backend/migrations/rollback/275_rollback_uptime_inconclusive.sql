-- Rollback for 275 (uptime: only outages count).
--
-- The application must roll back FIRST: the checker carrying 275's code writes 'inconclusive' checks and episodes
-- on every bot check or refusal, and the daily aggregation names the inconclusive_checks column.
--
-- What IS lost: the split between "couldn't check" and an outage. Episodes of the inconclusive kind are deleted
-- (the old constraint cannot hold them), and the daily count of inconclusive checks goes with its column. Raw
-- checks keep their 'inconclusive' status (uptime_checks.status has no constraint); the old code counts any
-- status other than 'up' against availability, so those days read lower until the code is rolled forward again.

SET lock_timeout = '5s';

DELETE FROM uptime_incidents WHERE status = 'inconclusive';
ALTER TABLE uptime_incidents DROP CONSTRAINT IF EXISTS uptime_incidents_status_check;
ALTER TABLE uptime_incidents ADD CONSTRAINT uptime_incidents_status_check
    CHECK (status IN ('down', 'degraded'));

ALTER TABLE uptime_daily_stats DROP COLUMN IF EXISTS inconclusive_checks;
