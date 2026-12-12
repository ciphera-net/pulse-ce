-- Connection metadata (one per site)
CREATE TABLE IF NOT EXISTS bunny_connections (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id UUID NOT NULL UNIQUE REFERENCES sites(id) ON DELETE CASCADE,
    org_id UUID NOT NULL,
    pull_zone_id BIGINT NOT NULL,
    pull_zone_name TEXT NOT NULL,
    encrypted_api_key BYTEA NOT NULL,
    status TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'syncing', 'error')),
    error_message TEXT,
    last_synced_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ DEFAULT NOW()
);

-- Daily CDN statistics
CREATE TABLE IF NOT EXISTS bunny_data (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    date DATE NOT NULL,
    bandwidth_used BIGINT NOT NULL DEFAULT 0,
    bandwidth_cached BIGINT NOT NULL DEFAULT 0,
    requests_served BIGINT NOT NULL DEFAULT 0,
    requests_cached BIGINT NOT NULL DEFAULT 0,
    error_3xx BIGINT NOT NULL DEFAULT 0,
    error_4xx BIGINT NOT NULL DEFAULT 0,
    error_5xx BIGINT NOT NULL DEFAULT 0,
    origin_response_time_avg DOUBLE PRECISION NOT NULL DEFAULT 0,
    CONSTRAINT idx_bunny_data_unique UNIQUE (site_id, date)
);

CREATE INDEX IF NOT EXISTS idx_bunny_data_site_date ON bunny_data (site_id, date);

-- Geographic bandwidth distribution (daily per-country)
CREATE TABLE IF NOT EXISTS bunny_geo_data (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    date DATE NOT NULL,
    country_code TEXT NOT NULL,
    bandwidth BIGINT NOT NULL DEFAULT 0,
    requests BIGINT NOT NULL DEFAULT 0,
    CONSTRAINT idx_bunny_geo_data_unique UNIQUE (site_id, date, country_code)
);

CREATE INDEX IF NOT EXISTS idx_bunny_geo_data_site_date ON bunny_geo_data (site_id, date);
