-- 196: Pulse holds a copy of teams (PULSE-84 phase 1, 26-09-2026).
--
-- Design: an internal note §7 Phase 1
-- (context: §3, §4.1, §4.3, §9). Option E moves teams out of ciphera-id and
-- into Pulse over seven phases; this is the first one, and by itself it
-- changes NO behaviour a customer or another service can see — nothing
-- reads this table yet.
--
-- 🔴 WHY A COPY BEFORE PULSE IS THE WRITER (§7's own warning, §9's risk
-- table). ciphera-id's Warden-directory comment says a copy in Pulse "would
-- drift the first time an org was renamed" — true only while ciphera-id is
-- still the writer, which is exactly Phases 1 through 4. A 60s poller
-- (internal/jobs) bounds that drift until Phase 5 makes this table the
-- record instead of a mirror. Kept UNPUBLISHED on purpose in the meantime:
-- not on /me, not in Warden before Phase 3, not read by anything but the
-- poller and the two writers below.
--
-- id IS ciphera-id's id, never a fresh one (§4.1): every organization_id
-- column already in Pulse (organization_members, sites, api_keys, …) stays
-- valid across every later phase with no re-keying anywhere. name / slug /
-- created_at come from ciphera-id's own organizations table, read-only, via
-- the poller. updated_at does NOT — ciphera-id's directory route carries no
-- such field — so it is Pulse's own observation of when name or slug last
-- differed from what Pulse already had (internal/database.UpsertOrganization).
-- onboarding_completed_at is different again: it is
-- Pulse's OWN fact from the moment this row is created — backfilled once,
-- on that first insert, as the earliest created_at of any site the team
-- ever had (deleted ones included, §7), else left null — and touched again
-- only by CreateSiteHandler stamping a team's first-ever site. The poller's
-- upsert never writes this column on a conflict, so neither writer can
-- clobber a value the other one set.
--
-- last_active_at on organization_members ships in the same migration
-- because it is Phase 1's other column (§4.3): touched by EnsureMembership
-- on a team-scoped authenticated request, throttled in-process to once
-- per 5 minutes per (organization, user) per replica.
--
-- ROLLBACK. rollback/196_organizations_copy.sql drops the column and the
-- table. Safe: nothing reads either yet.

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS organizations (
    id                      UUID PRIMARY KEY,
    name                    TEXT NOT NULL,
    slug                    TEXT NOT NULL UNIQUE,
    created_at              TIMESTAMPTZ NOT NULL,
    updated_at              TIMESTAMPTZ NOT NULL,
    onboarding_completed_at TIMESTAMPTZ
);

COMMENT ON TABLE organizations IS
    'Pulse''s copy of ciphera-id''s organizations table (PULSE-84 phase 1). id is ciphera-id''s id — never re-keyed. Filled and kept in sync by a 60s poller (internal/jobs.StartTeamDirectoryPoll) until Phase 5 makes Pulse the writer instead of a mirror. Unpublished: not read outside this process before Phase 3 (Warden) / Phase 5 (customer-visible). See an internal note';

COMMENT ON COLUMN organizations.onboarding_completed_at IS
    'Pulse''s own fact, not copied from ciphera-id. Null until backfilled once on this row''s first insert (earliest created_at among the team''s sites, deleted ones included) or stamped by CreateSiteHandler on the team''s first-ever site. Never overwritten once set: the poller''s upsert does not touch this column on conflict.';

-- No default, no rewrite: a nullable column with neither is metadata-only in
-- Postgres, so this is instant regardless of table size (12 rows in
-- production today).
ALTER TABLE organization_members
    ADD COLUMN IF NOT EXISTS last_active_at TIMESTAMPTZ;

COMMENT ON COLUMN organization_members.last_active_at IS
    'Touched by EnsureMembership on a team-scoped authenticated request, throttled in-process to once per 5 minutes per (organization, user) per replica (§4.3). Unread by anything before a later phase.';
