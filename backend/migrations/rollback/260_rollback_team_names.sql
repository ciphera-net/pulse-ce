-- Rollback for 260_team_names.sql. Drops the two triggers on organization_members, their functions and both
-- tables. Only with the binary reverted first: the team-names routes, the erase step and the retention sweep
-- read and write both tables. Every published key and sealed name is lost; browsers create keys again (one
-- password entry per person) and re-seal at their next session once a build that has them is back.
--
-- USAGE (manual, never applied by cmd/migrate):
--   psql -d your_database -f migrations/rollback/260_rollback_team_names.sql
SET lock_timeout = '5s';

BEGIN;
DROP TRIGGER IF EXISTS organization_members_clear_team_names ON organization_members;
DROP TRIGGER IF EXISTS organization_members_stamp_team_names ON organization_members;
DROP FUNCTION IF EXISTS team_sealed_names_clear_departure();
DROP FUNCTION IF EXISTS team_sealed_names_stamp_departure();
DROP TABLE IF EXISTS team_sealed_names;
DROP TABLE IF EXISTS team_identity_keys;
COMMIT;
