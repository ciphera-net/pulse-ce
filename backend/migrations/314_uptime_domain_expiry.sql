-- 314_uptime_domain_expiry.sql: a domain expiry check (08-12-2026, the Uptime module's phase 3; round 6's form, R15;
-- the page is round 13b's A, ruling R32; an internal note, "phase 3's
-- design").
--
-- An expiry check asks no page: once a day the checker reads the domain's registration from its registry over RDAP
-- (RFC 9083), found through IANA's bootstrap file (RFC 9224). It writes no check and opens no incident (a domain that
-- runs out is not an outage until it does); what the registry said is kept here, one row a check, and R32's page draws
-- it. url holds the registered domain read (example.com, not shop.example.com), config {"warn": days} when Pulse warns
-- by email (7, 14 or 30 days before; the warning itself is phase 3's last piece).
--
-- A read the registry did not answer keeps the facts of the last one it did (the image is not the attempt, as
-- site_captures keeps it): read_at and read_error say how the last attempt went, answered_at when the facts were read.
-- domain is the name the row was read for: a check edited to another domain reads again at once, and the facts of the
-- old one are never shown under the new.
SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS uptime_domain_facts (
    monitor_id    UUID PRIMARY KEY REFERENCES uptime_monitors(id) ON DELETE CASCADE,
    domain        TEXT NOT NULL CHECK (char_length(domain) <= 253),
    read_at       TIMESTAMPTZ NOT NULL,
    -- 'no registry service' (the TLD publishes no RDAP service), 'not found' (the registry has no such domain), or
    -- 'read failed: …'; NULL when the last read answered.
    read_error    TEXT CHECK (char_length(read_error) <= 300),
    answered_at   TIMESTAMPTZ,
    expires_at    TIMESTAMPTZ,
    registered_at TIMESTAMPTZ,
    registrar     TEXT CHECK (char_length(registrar) <= 200),
    registrar_url TEXT CHECK (char_length(registrar_url) <= 300),
    name_servers  TEXT[] NOT NULL DEFAULT '{}' CHECK (cardinality(name_servers) <= 13),
    transfer_lock BOOLEAN,
    dnssec        BOOLEAN
);

-- An expiry check holds when Pulse warns: one of the popup's three. Its clause in COALESCE(…, false) (a CHECK passes a
-- NULL expression: 309), the cast inside a CASE (311).
ALTER TABLE uptime_monitors DROP CONSTRAINT IF EXISTS uptime_monitors_expiry_check;
ALTER TABLE uptime_monitors ADD CONSTRAINT uptime_monitors_expiry_check CHECK (
    kind <> 'expiry' OR COALESCE(jsonb_typeof(config -> 'warn') = 'number'
        AND CASE WHEN (config ->> 'warn') ~ '^[0-9]{1,3}$'
                 THEN (config ->> 'warn')::int IN (7, 14, 30)
                 ELSE false END, false)
);
