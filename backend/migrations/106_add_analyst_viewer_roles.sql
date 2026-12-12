-- Migration 106: Add Analyst and Viewer built-in roles
-- Seeds the two new built-in roles for all existing organizations.

INSERT INTO organization_roles (organization_id, name, slug, is_builtin, color, permissions, created_at, updated_at)
SELECT DISTINCT m.organization_id, 'Analyst', 'analyst', TRUE, '#D97706',
    ARRAY[
        'sites.view',
        'analytics.view', 'analytics.export',
        'goals.manage', 'funnels.manage', 'reports.manage',
        'quarantine.view',
        'team.view'
    ],
    NOW(), NOW()
FROM organization_members m
WHERE NOT EXISTS (
    SELECT 1 FROM organization_roles r
    WHERE r.organization_id = m.organization_id AND r.slug = 'analyst'
)
ON CONFLICT (organization_id, slug) DO NOTHING;

INSERT INTO organization_roles (organization_id, name, slug, is_builtin, color, permissions, created_at, updated_at)
SELECT DISTINCT m.organization_id, 'Viewer', 'viewer', TRUE, '#6B7280',
    ARRAY[
        'sites.view',
        'analytics.view'
    ],
    NOW(), NOW()
FROM organization_members m
WHERE NOT EXISTS (
    SELECT 1 FROM organization_roles r
    WHERE r.organization_id = m.organization_id AND r.slug = 'viewer'
)
ON CONFLICT (organization_id, slug) DO NOTHING;
