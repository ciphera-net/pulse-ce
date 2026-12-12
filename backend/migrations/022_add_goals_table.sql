-- * Migration 022: Add goals table for optional goal configuration (display name + event name)
-- * One goal per event_name per site; optional funnel_steps for future funnel view

CREATE TABLE IF NOT EXISTS goals (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    event_name TEXT NOT NULL,
    funnel_steps JSONB,
    created_at TIMESTAMPTZ DEFAULT NOW(),
    updated_at TIMESTAMPTZ DEFAULT NOW(),
    UNIQUE(site_id, event_name)
);

CREATE INDEX IF NOT EXISTS idx_goals_site_id ON goals(site_id);

DROP TRIGGER IF EXISTS update_goals_updated_at ON goals;
CREATE TRIGGER update_goals_updated_at BEFORE UPDATE ON goals
    FOR EACH ROW EXECUTE FUNCTION update_updated_at_column();
