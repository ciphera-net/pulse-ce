-- 328_uptime_status_domains.sql: a status page on the site's own domain (the Uptime module's phase 6, release step 3;
-- rulings R25 and R41; the design in an internal note, "Phase 6's design").
--
-- Migration 324 made the columns (domain, domain_state, domain_checked_at). The setup popup now writes the domain (a
-- subdomain the owner points at domains.pulse.ciphera.net with a CNAME) with domain_state 'waiting', and the connector
-- (cmd/status-domains, the pulse-status-domains CronJob, under its own login pulse_status_domains) moves it to 'live'
-- once the hostname is on the status pull zone with its certificate, or 'failed' when Bunny refused one.
--
-- domain_seen_at is the last time the connector found the record pointing at Pulse. A live domain whose record has
-- been gone for a day goes back to 'waiting' and leaves the pull zone, so the popup never says "Connected" for a
-- domain that no longer reaches the page. NULL until the record is first seen.
SET lock_timeout = '5s';

ALTER TABLE uptime_status_pages ADD COLUMN IF NOT EXISTS domain_seen_at TIMESTAMPTZ;
