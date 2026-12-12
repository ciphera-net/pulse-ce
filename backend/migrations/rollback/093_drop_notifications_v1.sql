-- Rollback for 093_drop_notifications_v1.sql
-- Recreates the v1 notifications tables (originally added in migrations 031 + 032).

-- * In-app notifications table (org-scoped; all org members see the same notifications)

CREATE TABLE IF NOT EXISTS notifications (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id UUID NOT NULL,
    type TEXT NOT NULL,
    title TEXT NOT NULL,
    body TEXT,
    read BOOLEAN NOT NULL DEFAULT false,
    link_url TEXT,
    link_label TEXT,
    metadata JSONB,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_notifications_org_id ON notifications(organization_id);
CREATE INDEX IF NOT EXISTS idx_notifications_org_created ON notifications(organization_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_notifications_unread ON notifications(organization_id, read) WHERE read = false;

-- * Notification settings per organization (owners/admins can toggle categories).
-- * When no row exists for a category, notifications are enabled (default on).

CREATE TABLE IF NOT EXISTS notification_settings (
    organization_id UUID NOT NULL,
    category TEXT NOT NULL,
    enabled BOOLEAN NOT NULL DEFAULT true,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (organization_id, category)
);

CREATE INDEX IF NOT EXISTS idx_notification_settings_org ON notification_settings(organization_id);
