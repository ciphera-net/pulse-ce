-- Cerberus: persistent per-fingerprint reputation.
--
-- Why: the existing fingerprint sweeps (FindZeroEngagementFingerprints, the Redis
-- country-uniformity set) have a 24-hour memory and an 8-session threshold. Slow-drip
-- bots that run 2-4 sessions/day never cross an 8/24h bar and nothing accumulates
-- evidence across days. This table gives fingerprint detection a rolling 14-day memory,
-- mirroring the domain_reputation table's shape and lifecycle exactly.
--
-- Privacy: fp_hash is the EXISTING non-reversible SHA-256 of COARSE browser characteristics
-- (browser, os, device_type, language, timezone, screen_resolution) truncated to 32 hex
-- chars — the same value already computed for the Redis sweep. It is shared by thousands of
-- devices, is NOT a user identifier, carries no PII, is used solely for abuse detection, and
-- is purged 14 days after a fingerprint is last seen (see PurgeFingerprintReputation). This
-- matches the retention posture of domain_reputation and the events table.

CREATE TABLE IF NOT EXISTS fingerprint_reputation (
    fp_hash          TEXT PRIMARY KEY,                 -- sha256(coarse attrs)[:32], non-reversible
    total_sessions   INT NOT NULL DEFAULT 0,           -- distinct sessions in the rolling window
    engaged_sessions INT NOT NULL DEFAULT 0,           -- of those, with any engagement signal
    distinct_sites   INT NOT NULL DEFAULT 0,           -- distinct customer sites the fp appeared on
    action           TEXT NOT NULL DEFAULT 'monitor',  -- 'monitor' | 'quarantine'
    confidence       DOUBLE PRECISION NOT NULL DEFAULT 0,
    first_seen       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_seen        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Enforcement sweep filters on action; retention purge filters on last_seen.
CREATE INDEX IF NOT EXISTS idx_fp_reputation_action ON fingerprint_reputation (action);
CREATE INDEX IF NOT EXISTS idx_fp_reputation_last_seen ON fingerprint_reputation (last_seen);
