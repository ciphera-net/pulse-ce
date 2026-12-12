-- Add raw_ua column to quarantined_events ONLY (not events) to enable a
-- 7-day ground-truth calibration window for bot catch-rate analysis.
--
-- Privacy rationale: raw user-agent strings are sensitive — they enable
-- fingerprinting when combined with IP + screen size. The Pulse privacy
-- positioning says "no fingerprinting on real users", so we deliberately
-- do NOT add this column to the events table. It only lands on records
-- that Cerberus has already decided are bots. For confirmed-bot records,
-- retention is acceptable because these represent automation, not users.
--
-- Analysis playbook (after ~7 days of data):
--   SELECT COUNT(*), raw_ua FROM quarantined_events
--   WHERE quarantined_at >= NOW() - INTERVAL '7 days' AND raw_ua IS NOT NULL
--   GROUP BY raw_ua ORDER BY COUNT(*) DESC LIMIT 50;
-- Expect to see: HeadlessChrome, Puppeteer, Playwright, outdated Chrome
-- versions, and residential-proxy UAs that currently pass all other checks.

ALTER TABLE quarantined_events ADD COLUMN IF NOT EXISTS raw_ua TEXT;
