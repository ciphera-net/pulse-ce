-- Rollback of 309_uptime_check_texts.sql: drops the check that a word on a page and an API check hold their text. The
-- rows stay as they are. Roll back the checker first only if it should stop running these kinds (database
-- UptimeRunnableKinds back to page alone); with the check gone, the API's own validation is what keeps a row whole.

SET LOCAL lock_timeout = '5s';

ALTER TABLE uptime_monitors DROP CONSTRAINT IF EXISTS uptime_monitors_text_check;
