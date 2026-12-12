-- 304_organizations_setup_completed_at.sql: when a team passed the setup's plan step (07-12-2026, ruling R146).
--
-- The plan step is the last step of a team's onboarding: shown once, only to the team's owner, when they open their
-- dashboard after the site's first visit. Any choice on it finishes it on the server, so it never shows again on any
-- device: continuing for free or leaving the sheet by its "Go to the dashboard" link (POST
-- /api/v1/organizations/:id/complete-setup, the team's owner only), or a confirmed payment (the first-payment webhook
-- stamps it in the transaction that changes the plan, database.ApplySubscriptionActivation). GET /api/v1/me publishes
-- it per team as teams[].setup_completed_at; NULL is "the plan step was not passed yet". onboarding_completed_at (196)
-- cannot carry this: the server stamps it on the team's first site, and the dashboard heals it forward before any visit.
--
-- BACKFILL: every team that exists when this runs is stamped now(), so no team created before the deploy ever meets the
-- plan step. A team created after it starts NULL: the column has no default, and the one statement that inserts a team
-- (database.insertOrganizationWithOwnerTx) does not name it. The UPDATE never overwrites a stamp, so a second run
-- changes nothing that is set.
--
-- LOCK: ADD COLUMN of a nullable column with no default is a catalog change (no rewrite) under ACCESS EXCLUSIVE on
-- organizations, bounded below. The backfill then writes each row once inside the same transaction (cmd/migrate runs
-- each file in one), so the lock is held until the UPDATE of this small table (one row per team) commits. No foreign
-- key is added or dropped, so no other table is locked.
--
-- ROLLBACK: rollback/304_rollback_organizations_setup_completed_at.sql (the binary reverted first).

SET LOCAL lock_timeout = '5s';

ALTER TABLE organizations
  ADD COLUMN IF NOT EXISTS setup_completed_at TIMESTAMPTZ;

UPDATE organizations SET setup_completed_at = now() WHERE setup_completed_at IS NULL;
