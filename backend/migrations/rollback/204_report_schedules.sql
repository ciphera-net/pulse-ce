-- Rollback 204: drop report_schedules and the foreign key 204 added to report_snapshots.
-- The reports a schedule froze survive (their schedule_id stays as a dangling uuid, harmless:
-- nothing reads it without the table). Every schedule stops; nobody is emailed again.
SET lock_timeout = '5s';

ALTER TABLE report_snapshots DROP CONSTRAINT IF EXISTS report_snapshots_schedule_id_fkey;
DROP TABLE IF EXISTS report_schedules;
