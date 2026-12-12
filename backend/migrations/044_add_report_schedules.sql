-- * Report schedules for automated analytics delivery
CREATE TABLE IF NOT EXISTS report_schedules (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    organization_id UUID NOT NULL,

    -- * Channel config
    channel TEXT NOT NULL CHECK (channel IN ('email', 'slack', 'discord', 'webhook')),
    channel_config JSONB NOT NULL DEFAULT '{}',

    -- * Schedule config
    frequency TEXT NOT NULL CHECK (frequency IN ('daily', 'weekly', 'monthly')),
    timezone TEXT NOT NULL DEFAULT 'UTC',
    enabled BOOLEAN NOT NULL DEFAULT true,

    -- * Report content
    report_type TEXT NOT NULL DEFAULT 'summary' CHECK (report_type IN ('summary', 'pages', 'sources', 'goals')),

    -- * Tracking
    last_sent_at TIMESTAMPTZ,
    last_error TEXT,

    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_report_schedules_site_id ON report_schedules(site_id);
CREATE INDEX IF NOT EXISTS idx_report_schedules_enabled ON report_schedules(enabled, last_sent_at);
CREATE INDEX IF NOT EXISTS idx_report_schedules_site_count ON report_schedules(site_id, id);

DROP TRIGGER IF EXISTS update_report_schedules_updated_at ON report_schedules;
CREATE TRIGGER update_report_schedules_updated_at BEFORE UPDATE ON report_schedules
    FOR EACH ROW EXECUTE FUNCTION update_updated_at_column();
