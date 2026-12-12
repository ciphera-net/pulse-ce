-- Rollback for 217_site_retention_state.sql. Run it only together with reverting pulse-backend to a
-- build from before this table (pulse-backend#914): the rollup writer, the month rebuild and the
-- retention worker of any later build read or write it on every pass, and with the table dropped
-- every rollup write and every purge fails ("relation site_retention_state does not exist").
BEGIN;
DROP TABLE IF EXISTS site_retention_state;
COMMIT;
