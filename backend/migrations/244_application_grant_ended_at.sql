-- 244_application_grant_ended_at.sql — the clock of a claimed programme application's retention
-- (an internal note §3.2, ruled 19-10-2026: an approved and
-- claimed application is kept while its plan runs and 12 months after the grant ends).
--
-- WHY A COLUMN. Nothing durable records when a grant ended. While the team exists, its plan is live state
-- in organization_billing, but deleting the team erases that row (DeleteTeamCascade ->
-- DeleteOrganizationBilling) and, 90 days later, the team's org_deleted audit row too (the retention
-- sweep's deleted_team rule). So a rule that reads only live state cannot know when a deleted team's
-- grant ended. Measured 19-10-2026: one of the two production applications is exactly that case, its team
-- deleted three days after the claim.
--
-- WHO WRITES IT: only the retention sweeps (cmd/retention-sweeps, login pulse_retention, which holds
-- UPDATE on this column and no other). A run stamps it the first time it sees the programme's plan no
-- longer running for the application's team: the team gone, its plan changed, or no longer entitled.
-- For a deleted team the stamp is the team's org_deleted instant while that row still exists, otherwise
-- the run's clock: at a daily run at most about a day late, never early. A run clears it again if the plan
-- runs again (a restored team, a re-grant). The application is deleted 12 months after it. NULL while
-- the plan runs, and on every application that never named a team.
--
-- LOCK: ADD COLUMN with no default changes only the catalog, but it takes ACCESS EXCLUSIVE on
-- opensource_applications for that instant (a table of a few rows, read by Warden's queue and the claim
-- endpoint); lock_timeout bounds the wait. The COMMENT takes SHARE UPDATE EXCLUSIVE, bounded the same way.
--
-- ROLLBACK: rollback/244_rollback_application_grant_ended_at.sql drops the column. Only with the retention
-- sweep's image reverted (its CronJob is pinned by digest): the sweep reads and writes the column and
-- fails every run without it.

SET lock_timeout = '5s';

ALTER TABLE opensource_applications ADD COLUMN IF NOT EXISTS grant_ended_at TIMESTAMPTZ;

COMMENT ON COLUMN opensource_applications.grant_ended_at IS
	'When the programme plan this application granted was first seen to have stopped running (the team deleted, its plan changed, or no longer entitled). Set and cleared only by the retention sweeps (cmd/retention-sweeps); NULL while the plan runs. The application is deleted 12 months after it.';
