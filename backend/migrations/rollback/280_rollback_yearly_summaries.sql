-- Rollback of 280_yearly_summaries.sql. Only with the binary reverted first: the yearly summary job reads and writes
-- yearly_summaries every pass.
--
-- It forgets which years were handled. A job brought back inside the send window of a year's 1 January would read that
-- year again and produce again; Iris's dedup key drops the duplicate, so nobody gets a second email.
SET lock_timeout = '5s';
DROP TABLE IF EXISTS yearly_summaries;
