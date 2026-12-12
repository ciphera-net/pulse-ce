-- Rollback of 232_ingest_spool.sql. Only with INGEST_SHADOW off (or the binary reverted) and the
-- spool empty: a spooled batch is an event batch ClickHouse has not got yet.
SET lock_timeout = '5s';
DROP TABLE IF EXISTS ingest_spool;
