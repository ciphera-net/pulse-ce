-- 190: per-user colour theme (24-09-2026, PULSE-31).
--
-- WHY THIS EXISTS. The dashboard was dark-only, which is hard to read on a
-- black screen in daylight (community feedback, 21-09-2026). A person can now
-- choose Dark, Light, or Match system (follow the operating system's light/dark
-- setting). Design: an internal note
--
-- 🔴 THE ACCOUNT, NOT THE BROWSER. Ruling D3: choosing Light on
-- one device means every device that person signs in on shows Light. A
-- localStorage flag answers a question about a browser profile (migration 180's
-- header); this column answers it about the person. The browser keeps only a
-- cookie COPY of this value so the server can render the right palette before
-- first paint, and reconciles that copy to this column on load.
--
-- 🔴 'system' IS A MODE, NOT A RESOLVED THEME. It is resolved in CSS on each
-- device (prefers-color-scheme), never stored as whatever the device happened
-- to be showing — the same reason migration 188 stores 'local' rather than a
-- zone name. A laptop can be dark and a phone light under one 'system' value.
--
-- NOT NULL DEFAULT 'dark': dark stays the default for everyone (D2), so an
-- absent row and a fresh row both answer 'dark'. A nullable column would give
-- one state two spellings.
--
-- ROLLBACK. rollback/190_user_theme.sql drops the column. Safe: everyone
-- returns to dark, which is what they had.

SET lock_timeout = '5s';

ALTER TABLE user_preferences
    ADD COLUMN IF NOT EXISTS theme TEXT NOT NULL DEFAULT 'dark'
        CONSTRAINT user_preferences_theme_check
        CHECK (theme IN ('dark', 'light', 'system'));

COMMENT ON COLUMN user_preferences.theme IS
    'Colour theme this person chose: ''dark'' (default), ''light'', or ''system'' = follow the device''s OS setting, resolved in CSS per device and never stored as the resolved value.';
