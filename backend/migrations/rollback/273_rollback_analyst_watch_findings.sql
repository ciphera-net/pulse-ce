-- Rollback of 273_analyst_watch_findings.sql. Revert the binary first: the watcher job, the findings routes and the
-- question handler's finding_id path all read these.
SET lock_timeout = '5s';

ALTER TABLE barry_turns DROP COLUMN IF EXISTS asked_by_analyst;
DROP TABLE IF EXISTS analyst_watch_findings;
