-- 269_site_quiet_after.sql: each site's own quiet threshold (timing round 16, T16-1 A, ruled 12-11-2026; plan
-- an internal note, "Timing round 16").
--
-- A site counted as quiet (install_status "stalled", the "went quiet" email, the operator's dark-sites alert) after 14
-- days without an event, the same for every site. Measured on 90 days of production: busy sites never go a day without
-- an event, small sites go 1 to 5 days quiet and come back on their own. quiet_after_hours is the hours without an event
-- that make THIS site quiet: twice its longest quiet spell of the 30 days before its last active hour, at least 24 and
-- at most 168 (database.QuietAfterHours). The install-silent notifier refreshes it hourly from ClickHouse; NULL is
-- "not measured yet" (a new site, or no ClickHouse reader: staging, local development) and reads as 168.
--
-- 🔴 LOCK. ADD COLUMN takes an ACCESS EXCLUSIVE lock on `sites` for a moment (no default, so no rewrite; the CHECK
-- reads the table's rows once, all NULL). Behind a long reader it would queue every request that touches a site, so
-- lock_timeout bounds the wait as 230 does: on a busy table the migration gives up after 5 s, its transaction rolls back
-- with nothing changed, and the deploy fails visibly to be retried.
SET LOCAL lock_timeout = '5s';
ALTER TABLE sites ADD COLUMN IF NOT EXISTS quiet_after_hours integer
    CONSTRAINT sites_quiet_after_hours_range CHECK (quiet_after_hours BETWEEN 24 AND 168);
