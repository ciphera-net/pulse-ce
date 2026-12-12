-- 312_uptime_check_picture.sql: the picture of the page the checker got when an incident opened (08-12-2026, the
-- Uptime module's phase 2; ruling R17: the plain sentence and the picture first, the raw answer behind its
-- toggle; an internal note).
--
-- The lighthouse runner renders the check's address once its incident opens (performance.IncidentPictures, at most one
-- picture an hour for a check, one render at a time), and the picture lands on the row of what the checker saw
-- (migration 310): a WebP data URI, as site_captures keeps one, with its size. A check that got no answer has none.
-- The row, and so its picture, goes with its check.
SET lock_timeout = '5s';

ALTER TABLE uptime_check_seen
    ADD COLUMN IF NOT EXISTS picture TEXT CHECK (picture IS NULL OR length(picture) <= 3000000),
    ADD COLUMN IF NOT EXISTS picture_width INT,
    ADD COLUMN IF NOT EXISTS picture_height INT,
    ADD COLUMN IF NOT EXISTS picture_at TIMESTAMPTZ;
