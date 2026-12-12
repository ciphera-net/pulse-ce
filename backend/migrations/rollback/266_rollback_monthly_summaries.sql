-- Rollback of 266_monthly_summaries.sql. Only with the binary reverted first: the monthly summary job reads and writes
-- monthly_summaries every pass.
--
-- It forgets which months were handled. A job brought back inside the send window of a month's 1st would read that
-- month again and produce again; Iris's dedup key drops the duplicate, so nobody gets a second email.
SET lock_timeout = '5s';
DROP TABLE IF EXISTS monthly_summaries;
