-- Rollback for 154: recreates the privacy scanner tables' SCHEMA (103 + 111
-- combined), NOT their data. Restoring the feature itself would also need the
-- code removed by pulse #384 / pulse-backend #362.

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS privacy_scan_config (
    site_id UUID PRIMARY KEY REFERENCES sites(id) ON DELETE CASCADE,
    enabled BOOLEAN NOT NULL DEFAULT false,
    frequency TEXT NOT NULL DEFAULT 'weekly'
      CHECK (frequency IN ('daily', 'weekly', 'monthly')),
    next_scan_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS privacy_scan_results (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    third_party_scripts JSONB NOT NULL DEFAULT '[]',
    cookies JSONB NOT NULL DEFAULT '[]',
    security_headers JSONB NOT NULL DEFAULT '{}',
    privacy_score INT NOT NULL DEFAULT 0,
    issues JSONB NOT NULL DEFAULT '[]',
    triggered_by TEXT NOT NULL DEFAULT 'scheduled'
      CHECK (triggered_by IN ('scheduled', 'manual')),
    scanned_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    status TEXT CHECK (status IN ('success', 'failed')),
    error_message TEXT
);

CREATE INDEX IF NOT EXISTS idx_privacy_results_site_date ON privacy_scan_results (site_id, scanned_at DESC);
CREATE INDEX IF NOT EXISTS idx_privacy_config_next ON privacy_scan_config (next_scan_at) WHERE enabled = true;
