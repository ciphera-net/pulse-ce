-- Rollback of 249_weekly_summaries.sql. Only with the binary reverted first: the weekly summary job reads and writes
-- weekly_summaries every pass.
--
-- It forgets which weeks were handled. A job brought back inside a Monday's send window would read that week again
-- and produce again; Iris's dedup key drops the duplicate, so nobody gets a second email.
SET lock_timeout = '5s';
DROP TABLE IF EXISTS weekly_summaries;
