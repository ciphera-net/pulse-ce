-- GSC OAuth connections (one per site)
CREATE TABLE IF NOT EXISTS gsc_connections (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    org_id UUID NOT NULL,
    google_email TEXT NOT NULL,
    gsc_property TEXT NOT NULL,
    encrypted_tokens BYTEA NOT NULL,
    status TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'syncing', 'error')),
    error_message TEXT,
    last_synced_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_gsc_connections_site_id ON gsc_connections(site_id);
CREATE INDEX IF NOT EXISTS idx_gsc_connections_status ON gsc_connections(status);

-- GSC search performance data
CREATE TABLE IF NOT EXISTS gsc_data (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    date DATE NOT NULL,
    query TEXT NOT NULL,
    page TEXT NOT NULL,
    impressions INT NOT NULL DEFAULT 0,
    clicks INT NOT NULL DEFAULT 0,
    ctr DOUBLE PRECISION NOT NULL DEFAULT 0,
    position DOUBLE PRECISION NOT NULL DEFAULT 0
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_gsc_data_unique ON gsc_data(site_id, date, query, page);
CREATE INDEX IF NOT EXISTS idx_gsc_data_site_date ON gsc_data(site_id, date);
CREATE INDEX IF NOT EXISTS idx_gsc_data_site_query ON gsc_data(site_id, query);
