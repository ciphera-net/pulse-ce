-- Rollback of 235_drop_session_flows_and_path_transitions.sql: recreates the two EMPTY tables with
-- the definitions migration 046 gave them (equal to production's, read on the standby 11-10-2026).
-- The rows come back only from a pre-drop backup; no code reads or writes these tables any more,
-- so recreating them changes no behaviour.
SET LOCAL lock_timeout = '5s';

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
CREATE INDEX IF NOT EXISTS idx_session_flows_site_date ON session_flows (site_id, flow_date);
CREATE INDEX IF NOT EXISTS idx_session_flows_entry ON session_flows (site_id, flow_date, entry_path);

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
CREATE INDEX IF NOT EXISTS idx_path_transitions_site_date ON path_transitions (site_id, transition_date);
CREATE INDEX IF NOT EXISTS idx_path_transitions_lookup ON path_transitions (site_id, transition_date, step_index);
