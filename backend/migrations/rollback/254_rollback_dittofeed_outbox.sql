-- Rollback of 254_dittofeed_outbox.sql. Only with the binary reverted first: the outbox drainer, the message path and
-- the chokepoint read and write both tables. Rows still in dittofeed_outbox are events Dittofeed never received, and
-- undelivered dittofeed_messages rows are emails nobody sent: deliver or note them before dropping.
SET lock_timeout = '5s';
DROP TABLE IF EXISTS dittofeed_messages;
DROP TABLE IF EXISTS dittofeed_outbox;
