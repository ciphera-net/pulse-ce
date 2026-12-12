-- Rollback of 186_page_daily.sql.
--
-- ⚠️ THIS IS DESTRUCTIVE AND THE DATA IS NOT RECOVERABLE FROM RAW EVENTS PAST
-- RETENTION. That is the whole reason the table exists — see 186's header. A
-- rollback after events have purged loses history no backfill can rebuild.
-- Take a dump of page_daily first if the rollback is anything other than
-- "the migration was applied minutes ago and is being undone".
DROP TABLE IF EXISTS page_daily;
