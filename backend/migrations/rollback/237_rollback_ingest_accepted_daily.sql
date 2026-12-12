-- Rollback of 237_ingest_accepted_daily.sql. Only with the binary that counts reverted: every pod adds
-- to ingest_accepted_daily every 10 s (and rewrites its ingest_accepted_writers row), and the drift
-- check records its verdicts in ingest_drift_days.
SET lock_timeout = '5s';
DROP TABLE IF EXISTS ingest_drift_days;
DROP TABLE IF EXISTS ingest_accepted_writers;
DROP TABLE IF EXISTS ingest_accepted_daily;
