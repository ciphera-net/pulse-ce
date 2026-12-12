-- Rollback of 244_application_grant_ended_at.sql. Run it only with the retention sweep's image reverted
-- to one that does not read or write the column (the pulse-retention CronJob is pinned by digest): a sweep
-- that still uses it fails every run. What is lost is the recorded end of each claimed application's
-- grant; the next sweep with the column back stamps the ones whose plan no longer runs from that day.
SET lock_timeout = '5s';

ALTER TABLE opensource_applications DROP COLUMN IF EXISTS grant_ended_at;
