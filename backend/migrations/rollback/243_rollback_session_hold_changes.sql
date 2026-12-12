-- Rollback for 243_session_hold_changes.sql. Drops the trigger on cerberus_session_holds, its function
-- and the change table. Safe while pulse-cdc still carries the holds to ClickHouse (it does until
-- Phase 4 §4A.15's retirement). After pulse-cdc is retired, rolling back stops every hold change from
-- reaching pulse.conviction_holds: a conviction would then hide nothing and a release would show
-- nothing again until the carrier is back.
--
-- USAGE (manual, never applied by cmd/migrate):
--   psql -d your_database -f migrations/rollback/243_rollback_session_hold_changes.sql
SET lock_timeout = '5s';

BEGIN;
DROP TRIGGER IF EXISTS cerberus_session_holds_record_change ON cerberus_session_holds;
DROP FUNCTION IF EXISTS record_session_hold_change();
DROP TABLE IF EXISTS cerberus_session_hold_changes;
COMMIT;
