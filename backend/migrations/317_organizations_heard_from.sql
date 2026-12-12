-- 317_organizations_heard_from.sql: how a team heard about Pulse, asked once of its owner (08-12-2026, rulings R166 to
-- R169; an internal note, section 4b).
--
-- The person who signs up and makes the team answers "How did you hear about Pulse?" once, right after sign-up: one of
-- eight answers, or a skip. The answer is the team's, so it lives on the team's row and goes with it (the team's
-- deletion removes the row last, DeleteTeamCascade). Three columns:
--
--   heard_from        the outcome: google_search, google_ad, x, linkedin, friend, directory, ai_assistant, other or
--                     skipped (the owner's click, POST /api/v1/organizations/:id/heard-from), or not_asked (BACKFILL).
--                     NULL while the team's question is open.
--   heard_from_other  the words the owner added under "Other": 1 to 200 characters, only with other. NULL otherwise.
--   heard_from_at     when the outcome was recorded. NULL exactly when heard_from is.
--
-- The first outcome stands: the write is a compare-and-set on heard_from_at IS NULL (database.RecordHeardFrom), so a
-- second answer is refused (409) and the first is kept. GET /api/v1/me publishes teams[].heard_from_asked, false only
-- for the owner of a team whose question is open (Cloud; the Community Edition never asks); GET
-- /internal/admin/heard-from/weekly counts the outcomes per week of a team's creation for Warden. Neither ever sends
-- the words.
--
-- BACKFILL: every team that exists when this runs is stamped not_asked at now(). It was made before the question
-- existed, so it is never asked, the weekly numbers count it as not asked rather than not answered, and a write for it
-- is refused like a second answer. A team created after this starts NULL: the columns have no default, and the one
-- statement that inserts a team (database.insertOrganizationWithOwnerTx) does not name them. So the cutoff between the
-- two is this migration's own commit, recorded on the rows themselves: no date in the code that has to match the
-- deploy, and a restore keeps it. The UPDATE writes only rows with no outcome, so a second run keeps every recorded
-- outcome (it would stamp a team whose question is still open; cmd/migrate never runs a file twice).
--
-- CHECKS: the outcome is one of the ten values above; an outcome and its time are both set or both NULL; the words go
-- only with other and hold 1 to 200 characters (char_length counts characters, as the API does). The words' CHECK says
-- IS NOT DISTINCT FROM, not =, because a CHECK that comes out NULL passes: with =, words with no outcome at all would.
-- Each ADD follows a DROP IF EXISTS of the same name, so a second run of the file still applies.
--
-- LOCK: ADD COLUMN of three nullable columns with no default is a catalog change (no rewrite) under ACCESS EXCLUSIVE on
-- organizations, bounded below. The backfill then writes each row once and each CHECK scans the table, inside the same
-- transaction (cmd/migrate runs each file in one), so the lock is held until this small table (one row per team)
-- commits. No foreign key is added or dropped, so no other table is locked.
--
-- ROLLBACK: rollback/317_rollback_organizations_heard_from.sql (the binary reverted first).

SET LOCAL lock_timeout = '5s';

ALTER TABLE organizations
  ADD COLUMN IF NOT EXISTS heard_from TEXT,
  ADD COLUMN IF NOT EXISTS heard_from_other TEXT,
  ADD COLUMN IF NOT EXISTS heard_from_at TIMESTAMPTZ;

UPDATE organizations SET heard_from = 'not_asked', heard_from_at = now() WHERE heard_from_at IS NULL;

ALTER TABLE organizations DROP CONSTRAINT IF EXISTS organizations_heard_from_check;
ALTER TABLE organizations ADD CONSTRAINT organizations_heard_from_check
  CHECK (heard_from IN ('google_search', 'google_ad', 'x', 'linkedin', 'friend', 'directory', 'ai_assistant', 'other',
                        'skipped', 'not_asked'));

ALTER TABLE organizations DROP CONSTRAINT IF EXISTS organizations_heard_from_at_check;
ALTER TABLE organizations ADD CONSTRAINT organizations_heard_from_at_check
  CHECK ((heard_from IS NULL) = (heard_from_at IS NULL));

ALTER TABLE organizations DROP CONSTRAINT IF EXISTS organizations_heard_from_other_check;
ALTER TABLE organizations ADD CONSTRAINT organizations_heard_from_other_check
  CHECK (heard_from_other IS NULL
         OR (heard_from IS NOT DISTINCT FROM 'other' AND char_length(heard_from_other) BETWEEN 1 AND 200));
