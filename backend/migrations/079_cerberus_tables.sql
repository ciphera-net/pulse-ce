-- Cerberus: Unified Bot Detection Engine — quarantine and reputation tables

-- Quarantined events: mirrors the events table (minus bot_filtered) plus detection metadata
CREATE TABLE IF NOT EXISTS quarantined_events (
    id                  UUID PRIMARY KEY,
    site_id             UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    session_id          TEXT NOT NULL,
    event_name          TEXT NOT NULL,
    path                TEXT NOT NULL,
    referrer            TEXT,
    country             TEXT,
    city                TEXT,
    region              TEXT,
    language            TEXT,
    timezone            TEXT,
    device_type         TEXT,
    screen_resolution   TEXT,
    browser             TEXT,
    os                  TEXT,
    timestamp           TIMESTAMPTZ NOT NULL,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    duration            DOUBLE PRECISION,
    visible_duration    DOUBLE PRECISION,
    scroll_depth        SMALLINT,
    utm_source          TEXT,
    utm_medium          TEXT,
    utm_campaign        TEXT,
    utm_term            TEXT,
    utm_content         TEXT,
    properties          JSONB NOT NULL DEFAULT '{}',

    -- Detection metadata
    detection_reason    TEXT NOT NULL,
    detection_method    TEXT NOT NULL,
    confidence_score    DOUBLE PRECISION NOT NULL,
    detection_metadata  JSONB NOT NULL DEFAULT '{}',
    quarantined_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_quarantine_site_time
    ON quarantined_events (site_id, quarantined_at DESC);

CREATE INDEX IF NOT EXISTS idx_quarantine_reason
    ON quarantined_events (detection_reason, quarantined_at DESC);

CREATE INDEX IF NOT EXISTS idx_quarantine_session
    ON quarantined_events (site_id, session_id);

-- Domain reputation: global learned reputation for referrer domains
CREATE TABLE IF NOT EXISTS domain_reputation (
    domain      TEXT PRIMARY KEY,
    total_events INT NOT NULL DEFAULT 0,
    bot_events  INT NOT NULL DEFAULT 0,
    bot_ratio   DOUBLE PRECISION NOT NULL DEFAULT 0.0,
    confidence  TEXT NOT NULL DEFAULT 'low',
    action      TEXT NOT NULL DEFAULT 'monitor',
    source      TEXT NOT NULL DEFAULT 'learned',
    first_seen  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_seen   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_reputation_action
    ON domain_reputation (action);

CREATE INDEX IF NOT EXISTS idx_reputation_ratio
    ON domain_reputation (bot_ratio DESC);

-- Per-site overrides for domain reputation (allow/quarantine)
CREATE TABLE IF NOT EXISTS domain_reputation_overrides (
    site_id     UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    domain      TEXT NOT NULL,
    action      TEXT NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (site_id, domain)
);
