-- * Uptime: only outages count (23-11-2026). A check now has three results: up, down, or inconclusive
-- * (something answered in the site's place or refused the checker: a bot check, a 401/403/407/429, a redirect to
-- * another address). An inconclusive check counts neither for nor against availability, so the daily rollup needs
-- * its own count of them, and a confirmed run of them is an episode of its own kind: shown on the page as
-- * "Couldn't check", never as an outage.
-- * 'degraded' stays a legal value: rows written before this rule keep it, and the demo site's generator writes it.
SET lock_timeout = '5s';

ALTER TABLE uptime_daily_stats ADD COLUMN IF NOT EXISTS inconclusive_checks INT NOT NULL DEFAULT 0;

-- * The table holds a few dozen rows, so validating the replaced constraint in place is instant.
ALTER TABLE uptime_incidents DROP CONSTRAINT IF EXISTS uptime_incidents_status_check;
ALTER TABLE uptime_incidents ADD CONSTRAINT uptime_incidents_status_check
    CHECK (status IN ('down', 'degraded', 'inconclusive'));
