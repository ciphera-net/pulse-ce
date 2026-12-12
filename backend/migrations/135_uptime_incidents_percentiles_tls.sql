-- * Uptime rebuild data layer, DDL half (13-08-2026 design, decisions D2/D3/D4):
-- *   1. uptime_incidents — first-class downtime episodes. Until now a status
-- *      transition notified and persisted NOTHING: the recovery notification
-- *      hardcodes DowntimeSeconds: 0 and no table records when a monitor was
-- *      down. Beyond the 90-day raw-check retention, downtime history was
-- *      unreconstructable.
-- *   2. p50/p95 columns on uptime_daily_stats — avg/min/max only was the
-- *      whole latency story, and max is dominated by 30 s timeout rows even
-- *      on all-up days (measured live: avg 26 ms, max 30000 ms, 274/274 up).
-- *   3. TLS observation columns on uptime_monitors — the checker completes a
-- *      real TLS handshake every check and discards the certificate; the
-- *      uptime_ssl_expiring notification type has existed since the
-- *      notifications revamp with zero call sites.
-- *
-- * DDL ONLY — the backfills live in migration 136. cmd/migrate wraps each
-- * file in one transaction, so keeping the ALTERs (ACCESS EXCLUSIVE) in their
-- * own file releases those locks at this COMMIT instead of holding them
-- * through the backfill scans while the still-running old replicas write
-- * checks every 30 s (review finding, 13-08-2026).
-- *
-- * Timezone note: all day bucketing in this subsystem is UTC, matching the
-- * checker's aggregateStats (time.Now().UTC()). Uptime is deliberately the
-- * one subsystem on UTC days (decision D5) — re-bucketing frozen daily rows
-- * by site timezone is exactly the daily_stats drift landmine (see
-- * an internal note).

SET lock_timeout = '5s';

-- Step 1: incidents table. ended_at IS NULL = ongoing. The partial unique
-- index makes "at most one open incident per monitor" a database invariant,
-- not a checker promise — a double-open (e.g. lockless multi-replica fallback)
-- lands on ON CONFLICT instead of minting a duplicate episode.
CREATE TABLE IF NOT EXISTS uptime_incidents (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    monitor_id UUID NOT NULL REFERENCES uptime_monitors(id) ON DELETE CASCADE,
    started_at TIMESTAMPTZ NOT NULL,
    ended_at TIMESTAMPTZ,
    -- * Worst CONFIRMED status over the episode: 'down' beats 'degraded'.
    status TEXT NOT NULL CHECK (status IN ('down', 'degraded')),
    -- * Snapshot of the first confirmed failing check — the "cause" a human reads.
    first_error_message TEXT,
    first_status_code INT,
    -- * Count of confirmed non-up checks in the episode; finalized on close.
    failed_checks INT NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_uptime_incidents_monitor_started
    ON uptime_incidents(monitor_id, started_at DESC);
CREATE UNIQUE INDEX IF NOT EXISTS uq_uptime_incidents_open
    ON uptime_incidents(monitor_id) WHERE ended_at IS NULL;

-- Step 2: percentile columns. Nullable on purpose: a day whose raw checks are
-- already purged cannot be recomputed, and NULL renders as an em dash — never
-- a fabricated number (engineering principle: nullable state over sentinels).
ALTER TABLE uptime_daily_stats ADD COLUMN IF NOT EXISTS p50_response_time_ms INT;
ALTER TABLE uptime_daily_stats ADD COLUMN IF NOT EXISTS p95_response_time_ms INT;

-- Step 3: TLS observation columns. tls_expiry_notified_for records the exact
-- NotAfter we already notified about, so the expiry notification fires once
-- per certificate and re-arms itself when the cert is renewed (a new NotAfter),
-- with no separate notification-state table.
ALTER TABLE uptime_monitors ADD COLUMN IF NOT EXISTS tls_expires_at TIMESTAMPTZ;
ALTER TABLE uptime_monitors ADD COLUMN IF NOT EXISTS tls_issuer TEXT;
ALTER TABLE uptime_monitors ADD COLUMN IF NOT EXISTS tls_checked_at TIMESTAMPTZ;
ALTER TABLE uptime_monitors ADD COLUMN IF NOT EXISTS tls_expiry_notified_for TIMESTAMPTZ;
