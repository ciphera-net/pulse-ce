-- Rollback of 282_daily_summaries.sql. Only with the binary reverted first: the daily summary job reads and writes
-- daily_summaries every pass.
--
-- It forgets which days were handled. A job brought back inside the send window of a morning would read that day again
-- and produce again; Iris's dedup key drops the duplicate, so nobody gets a second email.
SET lock_timeout = '5s';
DROP TABLE IF EXISTS daily_summaries;
