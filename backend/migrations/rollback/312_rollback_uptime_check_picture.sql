-- Rollback of 312_uptime_check_picture.sql: drops the pictures of what the checker got. Roll back the code that writes
-- and reads them first (database SetUptimeCheckPicture, UptimePictureTakenSince, GetUptimeCheckSeen's picture columns,
-- performance.IncidentPictures), or its statements will error. The steps and raw answers stay.

SET LOCAL lock_timeout = '5s';

ALTER TABLE uptime_check_seen
    DROP COLUMN IF EXISTS picture_at,
    DROP COLUMN IF EXISTS picture_height,
    DROP COLUMN IF EXISTS picture_width,
    DROP COLUMN IF EXISTS picture;
