-- Rollback 195: the analytics-import core.
--
-- ⚠️ Drops every import and all imported history. It does NOT revoke the credentials live
-- imports hold at their sources (a Google refresh token, a pasted API key), nor the ones still
-- waiting in data_import_revocations: cancel each live import through the product first, then
-- let the worker drain the queue (SELECT count(*) FROM data_import_revocations = 0), or the
-- grants outlive the rows that recorded them. Safe without those steps only while no import has
-- ever been connected.
--
-- Order: the children (composite foreign keys) before data_imports, whose drop takes its two
-- triggers with it; then the trigger function, the queue, and the sites column.

SET lock_timeout = '5s';

DROP TABLE IF EXISTS imported_dimensions;
DROP TABLE IF EXISTS imported_acquisition;
DROP TABLE IF EXISTS imported_monthly;
DROP TABLE IF EXISTS imported_daily;
DROP TABLE IF EXISTS data_imports;
DROP FUNCTION IF EXISTS data_imports_queue_revocation();
DROP TABLE IF EXISTS data_import_revocations;

ALTER TABLE sites DROP COLUMN IF EXISTS import_through;
