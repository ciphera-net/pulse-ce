-- 188: per-user time display (18-09-2026).
--
-- WHY THIS EXISTS. An organisation's members sit in different timezones, and
-- until now every INSTANT Pulse showed them rendered in one of two unlabelled
-- zones: site-level surfaces (uptime, performance, visitors) in the site's
-- zone, account-level surfaces (devices, API keys, billing, audit) in the
-- browser's. This column lets a person choose the clock every instant is shown
-- on: the website's own timezone (the default — in step with the daily bars),
-- their own device's, or UTC.
--
-- 🔴 A MODE, NOT A ZONE. 'local' is resolved at RENDER time from the browser,
-- never stored as an IANA name: a person's "my timezone" moves from laptop to
-- phone to hotel, and a stored zone would follow the device they saved it on
-- (the localStorage-tour-flag mistake in a new coat, migration 180's header).
-- The notification digest zone (recipient_preferences.timezone, in Iris) is a
-- fixed IANA name because a scheduler runs when no browser is present; this is
-- a different question and deliberately a different field.
--
-- 🔴 DAY-BUCKETED DATA IS NOT AFFECTED. daily_stats, uptime days, funnels and
-- the identity salts are the site's calendar, frozen at write time; nothing
-- reads this column server-side except the preferences handler. See
-- an internal note §2 for why viewer-local
-- days were refused.
--
-- NOT NULL DEFAULT 'site': an absent row already answers as "no stamps yet"
-- (migration 180), and for this field the default IS the right answer for a
-- fresh account, so the API reports 'site' for a missing row rather than null.
--
-- ROLLBACK. rollback/188_user_time_display.sql drops the column. Safe: everyone
-- returns to site time, which is what they had.

SET lock_timeout = '5s';

ALTER TABLE user_preferences
    ADD COLUMN IF NOT EXISTS time_display TEXT NOT NULL DEFAULT 'site'
        CONSTRAINT user_preferences_time_display_check
        CHECK (time_display IN ('site', 'local', 'utc'));

COMMENT ON COLUMN user_preferences.time_display IS
    'How this person wants INSTANTS rendered: ''site'' = each website''s own timezone (default, in step with the daily bars); ''local'' = the browser''s zone at render time (a mode, never a stored IANA name); ''utc''. Day-bucketed data is always the site''s calendar and is unaffected.';
