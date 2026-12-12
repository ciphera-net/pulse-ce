-- 311_uptime_port_and_dns.sql: the settings a port and a DNS check need (08-12-2026, the Uptime module's phase 2;
-- an internal note).
--
-- The API writes a port check as config {"port": <1 to 65535>} and a DNS check as {"record": "A" | "AAAA" | "CNAME" |
-- "MX" | "TXT", "points_to": "<1 to 255 characters>"} (internal/api/uptime_checks.go), and the checker reads them on
-- every check (internal/uptime/netchecks.go). The table refuses a row of either kind without them, as 309 does for a
-- word and an API check. Every row in production is a page, word or API check, which this does not touch.
--
-- 🔴 Each clause is wrapped in COALESCE(…, false) (a CHECK passes a NULL expression; see 309), and the port's cast sits
-- inside a CASE: SQL does not promise to evaluate AND left to right, so `x ~ '^[0-9]+$' AND x::int …` can run the cast
-- on "5.5" and raise an error instead of refusing the row.
SET lock_timeout = '5s';

ALTER TABLE uptime_monitors DROP CONSTRAINT IF EXISTS uptime_monitors_net_check;
ALTER TABLE uptime_monitors ADD CONSTRAINT uptime_monitors_net_check CHECK (
    (kind <> 'port' OR COALESCE(jsonb_typeof(config -> 'port') = 'number'
        AND CASE WHEN (config ->> 'port') ~ '^[0-9]{1,5}$'
                 THEN (config ->> 'port')::int BETWEEN 1 AND 65535
                 ELSE false END, false))
    AND (kind <> 'dns' OR COALESCE((config ->> 'record') IN ('A', 'AAAA', 'CNAME', 'MX', 'TXT')
        AND jsonb_typeof(config -> 'points_to') = 'string'
        AND length(config ->> 'points_to') BETWEEN 1 AND 255, false))
);
