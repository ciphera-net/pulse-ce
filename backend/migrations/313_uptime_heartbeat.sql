-- 313_uptime_heartbeat.sql: a heartbeat check (08-12-2026, the Uptime module's phase 3; round 6's form, R15;
-- an internal note, "phase 3's design").
--
-- A heartbeat is not asked by Pulse: the site's own job calls https://pulse-api.ciphera.net/heartbeat/<token> each time
-- it runs. heartbeat_token is that address's secret (32 lower-case hex characters, 128 random bits), unique so a ping
-- finds its check; last_ping_at is when the last call came. The checker turns a new ping into an up check and a missed
-- one (no call within its interval and the grace in config {"grace": seconds}) into a down check. A heartbeat asks no
-- address, so its url is empty.
SET lock_timeout = '5s';

ALTER TABLE uptime_monitors
    ADD COLUMN IF NOT EXISTS heartbeat_token TEXT,
    ADD COLUMN IF NOT EXISTS last_ping_at TIMESTAMPTZ;

CREATE UNIQUE INDEX IF NOT EXISTS uq_uptime_monitors_heartbeat_token
    ON uptime_monitors (heartbeat_token) WHERE heartbeat_token IS NOT NULL;

-- A heartbeat holds its token and its grace (one of the popup's three), and only a heartbeat holds a token. Each
-- clause in COALESCE(…, false) (a CHECK passes a NULL expression: 309), the grace's cast inside a CASE (311).
ALTER TABLE uptime_monitors DROP CONSTRAINT IF EXISTS uptime_monitors_heartbeat_check;
ALTER TABLE uptime_monitors ADD CONSTRAINT uptime_monitors_heartbeat_check CHECK (
    (kind <> 'heartbeat' OR COALESCE(heartbeat_token ~ '^[0-9a-f]{32}$'
        AND jsonb_typeof(config -> 'grace') = 'number'
        AND CASE WHEN (config ->> 'grace') ~ '^[0-9]{1,6}$'
                 THEN (config ->> 'grace')::int IN (300, 900, 3600)
                 ELSE false END, false))
    AND (kind = 'heartbeat' OR heartbeat_token IS NULL)
);
