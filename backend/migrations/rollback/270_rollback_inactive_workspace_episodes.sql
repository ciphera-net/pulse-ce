-- Rollback for 270_inactive_workspace_episodes.sql. Drops the inactive-workspace rule's ledger: every open episode,
-- the dates its warnings announced and the record of who was told what are lost, so a later binary would open new
-- episodes and warn again from the start. Only with the binary reverted first (the inactivedeletion job reads and
-- writes both tables), and never once a deletion has happened: the members table is then the only record of whose
-- Ciphera ID account is still owed an erase.
--
-- USAGE (manual, never applied by cmd/migrate):
--   psql -d your_database -f migrations/rollback/270_rollback_inactive_workspace_episodes.sql
SET lock_timeout = '5s';

DROP TABLE IF EXISTS inactive_workspace_members;
DROP TABLE IF EXISTS inactive_workspace_episodes;
