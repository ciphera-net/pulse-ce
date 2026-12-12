-- * Uptime monitoring tables for tracking site/component availability

-- * Monitors: individual URL endpoints to check
CREATE TABLE IF NOT EXISTS uptime_monitors (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    url TEXT NOT NULL,
    check_interval_seconds INT NOT NULL DEFAULT 300,
    expected_status_code INT NOT NULL DEFAULT 200,
    timeout_seconds INT NOT NULL DEFAULT 30,
    enabled BOOLEAN NOT NULL DEFAULT true,
    last_checked_at TIMESTAMPTZ,
    last_status TEXT NOT NULL DEFAULT 'unknown',
    last_response_time_ms INT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TRIGGER update_uptime_monitors_updated_at BEFORE UPDATE ON uptime_monitors
    FOR EACH ROW EXECUTE FUNCTION update_updated_at_column();

CREATE INDEX IF NOT EXISTS idx_uptime_monitors_site_id ON uptime_monitors(site_id);
CREATE INDEX IF NOT EXISTS idx_uptime_monitors_enabled ON uptime_monitors(enabled) WHERE enabled = true;

-- * Checks: individual ping results
CREATE TABLE IF NOT EXISTS uptime_checks (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    monitor_id UUID NOT NULL REFERENCES uptime_monitors(id) ON DELETE CASCADE,
    status TEXT NOT NULL,
    response_time_ms INT,
    status_code INT,
    error_message TEXT,
    checked_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_uptime_checks_monitor_id ON uptime_checks(monitor_id);
CREATE INDEX IF NOT EXISTS idx_uptime_checks_checked_at ON uptime_checks(checked_at);
CREATE INDEX IF NOT EXISTS idx_uptime_checks_monitor_checked ON uptime_checks(monitor_id, checked_at DESC);

-- * Daily stats: aggregated daily uptime percentages
CREATE TABLE IF NOT EXISTS uptime_daily_stats (
    monitor_id UUID NOT NULL REFERENCES uptime_monitors(id) ON DELETE CASCADE,
    date DATE NOT NULL,
    total_checks INT NOT NULL DEFAULT 0,
    successful_checks INT NOT NULL DEFAULT 0,
    failed_checks INT NOT NULL DEFAULT 0,
    degraded_checks INT NOT NULL DEFAULT 0,
    avg_response_time_ms DOUBLE PRECISION NOT NULL DEFAULT 0,
    min_response_time_ms INT,
    max_response_time_ms INT,
    uptime_percentage NUMERIC(5,2) NOT NULL DEFAULT 100.00,
    PRIMARY KEY (monitor_id, date)
);
