-- Rollback 200: drop both foreign keys and re-create deleted_organizations,
-- empty. It cannot restore the rows the table held before this migration —
-- Phase 7's own pre-flight requires the estate to have zero legacy-path
-- traffic before this ships — nor the self-heal writers Phase 7 deletes in
-- the same release. See the migration's own header.
SET lock_timeout = '5s';

ALTER TABLE organization_roles
    DROP CONSTRAINT IF EXISTS fk_organization_roles_organization;

ALTER TABLE organization_members
    DROP CONSTRAINT IF EXISTS fk_organization_members_organization;

CREATE TABLE IF NOT EXISTS deleted_organizations (
    organization_id UUID PRIMARY KEY,
    deleted_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
