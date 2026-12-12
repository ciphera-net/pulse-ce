-- Rollback for 264_team_emails.sql. Restores migration 260's two membership trigger functions (their 260 bodies,
-- without the team_sealed_emails statements), drops the role trigger and its function, then the table. Only with
-- the binary reverted first: the team-emails routes, the erase step and the retention sweep read and write the
-- table. Every sealed email is lost; browsers seal them again at their next session once a build that has them
-- is back.
--
-- 🔴 The functions go back BEFORE the table goes, in one transaction: a membership trigger whose function still
-- names a dropped table fails every membership insert and delete (a join, a leave, a removal) until it is fixed.
--
-- USAGE (manual, never applied by cmd/migrate):
--   psql -d your_database -f migrations/rollback/264_rollback_team_emails.sql
SET lock_timeout = '5s';

BEGIN;
CREATE OR REPLACE FUNCTION team_sealed_names_stamp_departure() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    UPDATE team_sealed_names SET sender_left_at = now()
     WHERE organization_id = OLD.organization_id AND sender_id = OLD.user_id AND sender_left_at IS NULL;
    RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION team_sealed_names_clear_departure() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    UPDATE team_sealed_names SET sender_left_at = NULL
     WHERE organization_id = NEW.organization_id AND sender_id = NEW.user_id AND sender_left_at IS NOT NULL;
    RETURN NULL;
END;
$$;

DROP TRIGGER IF EXISTS organization_members_role_team_emails ON organization_members;
DROP FUNCTION IF EXISTS team_sealed_emails_drop_for_non_admin();
DROP TABLE IF EXISTS team_sealed_emails;
COMMIT;
