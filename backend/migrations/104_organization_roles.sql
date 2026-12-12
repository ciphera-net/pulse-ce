-- Migration 104: Organization Roles (RBAC)
-- Creates custom roles system with permission-based access control.

-- 0. Ensure organization_members exists (created by ciphera-id in production,
--    but may not exist in CI test databases that only run pulse migrations)
CREATE TABLE IF NOT EXISTS organization_members (
    organization_id UUID NOT NULL,
    user_id         UUID NOT NULL,
    role            TEXT NOT NULL CHECK (role IN ('owner', 'admin', 'member')),
    joined_at       TIMESTAMPTZ DEFAULT NOW(),
    PRIMARY KEY (organization_id, user_id)
);
CREATE INDEX IF NOT EXISTS idx_organization_members_user_id ON organization_members (user_id);

-- 1. Create the organization_roles table
CREATE TABLE organization_roles (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id UUID NOT NULL,
    name            TEXT NOT NULL,
    slug            TEXT NOT NULL,
    is_builtin      BOOLEAN NOT NULL DEFAULT FALSE,
    color           TEXT,
    permissions     TEXT[] NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (organization_id, slug)
);

CREATE INDEX idx_org_roles_org ON organization_roles (organization_id);

-- 2. Seed built-in roles for every existing organization.
-- We derive the org list from organization_members since there's no organizations table.
-- Owner role: all permissions (resolved dynamically, but stored for reference)
INSERT INTO organization_roles (organization_id, name, slug, is_builtin, permissions)
SELECT DISTINCT organization_id, 'Owner', 'owner', TRUE,
    ARRAY[
        'sites.view', 'sites.create', 'sites.edit', 'sites.delete', 'sites.reset_data',
        'analytics.view', 'analytics.export',
        'goals.manage', 'funnels.manage', 'reports.manage',
        'integrations.manage',
        'uptime.manage', 'pagespeed.manage', 'privacy_scan.manage',
        'quarantine.view', 'quarantine.manage',
        'billing.view', 'billing.manage',
        'team.view', 'team.invite', 'team.manage',
        'roles.manage',
        'notification_settings.manage', 'webhooks.manage',
        'audit.view',
        'org.delete'
    ]
FROM organization_members;

-- Admin role
INSERT INTO organization_roles (organization_id, name, slug, is_builtin, permissions)
SELECT DISTINCT organization_id, 'Admin', 'admin', TRUE,
    ARRAY[
        'sites.view', 'sites.create', 'sites.edit', 'sites.delete',
        'analytics.view', 'analytics.export',
        'goals.manage', 'funnels.manage', 'reports.manage',
        'integrations.manage',
        'uptime.manage', 'pagespeed.manage', 'privacy_scan.manage',
        'quarantine.view', 'quarantine.manage',
        'billing.view',
        'team.view', 'team.invite', 'team.manage',
        'notification_settings.manage', 'webhooks.manage',
        'audit.view'
    ]
FROM organization_members;

-- Member role
INSERT INTO organization_roles (organization_id, name, slug, is_builtin, permissions)
SELECT DISTINCT organization_id, 'Member', 'member', TRUE,
    ARRAY[
        'sites.view',
        'analytics.view', 'analytics.export',
        'quarantine.view',
        'billing.view',
        'team.view'
    ]
FROM organization_members;

-- 3. Add role_id column to organization_members and backfill
ALTER TABLE organization_members ADD COLUMN role_id UUID;

UPDATE organization_members m
SET role_id = r.id
FROM organization_roles r
WHERE r.organization_id = m.organization_id
  AND r.slug = m.role;

-- Now make it NOT NULL and add the FK
ALTER TABLE organization_members ALTER COLUMN role_id SET NOT NULL;
ALTER TABLE organization_members
    ADD CONSTRAINT fk_member_role
    FOREIGN KEY (role_id) REFERENCES organization_roles(id);

-- 4. Drop the check constraint (if exists) and the old role text column
ALTER TABLE organization_members DROP CONSTRAINT IF EXISTS organization_members_role_check;
ALTER TABLE organization_members DROP COLUMN IF EXISTS role;

-- 5. Also seed roles for the orphaned org that has sites but no members
-- (org 3aa32d6a from the audit — has docs.ciphera.net but no members).
-- We get these orgs from the sites table.
INSERT INTO organization_roles (organization_id, name, slug, is_builtin, permissions)
SELECT DISTINCT s.organization_id, 'Owner', 'owner', TRUE,
    ARRAY[
        'sites.view', 'sites.create', 'sites.edit', 'sites.delete', 'sites.reset_data',
        'analytics.view', 'analytics.export',
        'goals.manage', 'funnels.manage', 'reports.manage',
        'integrations.manage',
        'uptime.manage', 'pagespeed.manage', 'privacy_scan.manage',
        'quarantine.view', 'quarantine.manage',
        'billing.view', 'billing.manage',
        'team.view', 'team.invite', 'team.manage',
        'roles.manage',
        'notification_settings.manage', 'webhooks.manage',
        'audit.view',
        'org.delete'
    ]
FROM sites s
WHERE NOT EXISTS (
    SELECT 1 FROM organization_roles r
    WHERE r.organization_id = s.organization_id AND r.slug = 'owner'
)
ON CONFLICT (organization_id, slug) DO NOTHING;

INSERT INTO organization_roles (organization_id, name, slug, is_builtin, permissions)
SELECT DISTINCT s.organization_id, 'Admin', 'admin', TRUE,
    ARRAY[
        'sites.view', 'sites.create', 'sites.edit', 'sites.delete',
        'analytics.view', 'analytics.export',
        'goals.manage', 'funnels.manage', 'reports.manage',
        'integrations.manage',
        'uptime.manage', 'pagespeed.manage', 'privacy_scan.manage',
        'quarantine.view', 'quarantine.manage',
        'billing.view',
        'team.view', 'team.invite', 'team.manage',
        'notification_settings.manage', 'webhooks.manage',
        'audit.view'
    ]
FROM sites s
WHERE NOT EXISTS (
    SELECT 1 FROM organization_roles r
    WHERE r.organization_id = s.organization_id AND r.slug = 'admin'
)
ON CONFLICT (organization_id, slug) DO NOTHING;

INSERT INTO organization_roles (organization_id, name, slug, is_builtin, permissions)
SELECT DISTINCT s.organization_id, 'Member', 'member', TRUE,
    ARRAY[
        'sites.view',
        'analytics.view', 'analytics.export',
        'quarantine.view',
        'billing.view',
        'team.view'
    ]
FROM sites s
WHERE NOT EXISTS (
    SELECT 1 FROM organization_roles r
    WHERE r.organization_id = s.organization_id AND r.slug = 'member'
)
ON CONFLICT (organization_id, slug) DO NOTHING;
