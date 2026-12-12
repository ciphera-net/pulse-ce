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
