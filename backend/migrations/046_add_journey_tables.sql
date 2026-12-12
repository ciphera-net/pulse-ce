-- Session flows: one row per session per day with full page sequence
CREATE TABLE IF NOT EXISTS session_flows (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    flow_date DATE NOT NULL,
    session_id TEXT NOT NULL,
    page_sequence JSONB NOT NULL,
    entry_path TEXT NOT NULL,
    exit_path TEXT NOT NULL,
    pageviews INT NOT NULL,
    duration_seconds DOUBLE PRECISION,
    referrer TEXT,
    country TEXT,
    device_type TEXT,
    created_at TIMESTAMPTZ DEFAULT NOW(),
    UNIQUE (site_id, flow_date, session_id)
);

CREATE INDEX idx_session_flows_site_date ON session_flows (site_id, flow_date);
CREATE INDEX idx_session_flows_entry ON session_flows (site_id, flow_date, entry_path);

-- Path transitions: pre-aggregated page-to-page pairs per day
CREATE TABLE IF NOT EXISTS path_transitions (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    transition_date DATE NOT NULL,
    from_path TEXT NOT NULL,
    to_path TEXT NOT NULL,
    step_index INT NOT NULL,
    session_count INT NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ DEFAULT NOW(),
    UNIQUE (site_id, transition_date, from_path, to_path, step_index)
);

CREATE INDEX idx_path_transitions_site_date ON path_transitions (site_id, transition_date);
CREATE INDEX idx_path_transitions_lookup ON path_transitions (site_id, transition_date, step_index);
