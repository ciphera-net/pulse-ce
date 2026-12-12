-- * Add PageSpeed Insights tables
-- * pagespeed_config: per-site PSI configuration (frequency, enabled, next check)
-- * pagespeed_checks: individual PSI audit results (mobile + desktop per check)

CREATE TABLE IF NOT EXISTS pagespeed_config (
    site_id UUID PRIMARY KEY REFERENCES sites(id) ON DELETE CASCADE,
    enabled BOOLEAN NOT NULL DEFAULT false,
    frequency TEXT NOT NULL DEFAULT 'weekly' CHECK (frequency IN ('daily', 'weekly', 'monthly')),
    url TEXT,
    next_check_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS pagespeed_checks (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    strategy TEXT NOT NULL CHECK (strategy IN ('mobile', 'desktop')),
    performance_score REAL,
    accessibility_score REAL,
    best_practices_score REAL,
    seo_score REAL,
    lcp_ms INT,
    cls REAL,
    tbt_ms INT,
    fcp_ms INT,
    si_ms INT,
    tti_ms INT,
    audits JSONB,
    triggered_by TEXT NOT NULL DEFAULT 'scheduled' CHECK (triggered_by IN ('scheduled', 'manual')),
    checked_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX idx_pagespeed_checks_site_strategy_date ON pagespeed_checks (site_id, strategy, checked_at DESC);
CREATE INDEX idx_pagespeed_config_next_check ON pagespeed_config (next_check_at) WHERE enabled = true;
