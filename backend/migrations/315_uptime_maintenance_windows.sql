-- 315_uptime_maintenance_windows.sql: planned work (08-12-2026, the Uptime module's phase 5; round 8, rulings R4
-- and R19 to R22; an internal note, "Phase 5's design").
--
-- A window is the first occurrence of some work (starts_at, ends_at: at most a day long) and how it repeats: once, every
-- week or every month, at the same wall-clock times in the SITE's time zone (a monthly window on the 31st skips the
-- months without one). The checks it covers are the join table's rows (a deleted check leaves its windows). A check of
-- a covered monitor that is not up inside an occurrence is kept with effective_status 'maintenance' and counts neither
-- way, opens no incident and sends no email.
--
-- The notice is what the site's own page may show of it (R4: off by default, 120 characters of plain text; R22: where
-- it shows, a bar across the top by default). notice_link (the status page link) waits for the status page (phase 6).
-- "End the work now" ends ONE occurrence (ended_occurrence, its start) at ended_early_at; the repeats after it stand.
SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS uptime_maintenance_windows (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id          UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    name             TEXT NOT NULL CHECK (char_length(name) BETWEEN 1 AND 100),
    starts_at        TIMESTAMPTZ NOT NULL,
    ends_at          TIMESTAMPTZ NOT NULL,
    repeats          TEXT NOT NULL DEFAULT 'once' CHECK (repeats IN ('once', 'weekly', 'monthly')),
    notice_on        BOOLEAN NOT NULL DEFAULT false,
    notice_look      TEXT NOT NULL DEFAULT 'top' CHECK (notice_look IN ('top', 'bottom', 'corner')),
    notice_text      TEXT NOT NULL DEFAULT '' CHECK (char_length(notice_text) <= 120),
    notice_link      BOOLEAN NOT NULL DEFAULT false,
    ended_occurrence TIMESTAMPTZ,
    ended_early_at   TIMESTAMPTZ,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uptime_maintenance_windows_length CHECK (ends_at > starts_at AND ends_at <= starts_at + interval '24 hours'),
    CONSTRAINT uptime_maintenance_windows_ended CHECK ((ended_occurrence IS NULL) = (ended_early_at IS NULL))
);
CREATE INDEX IF NOT EXISTS idx_uptime_maintenance_windows_site ON uptime_maintenance_windows (site_id);

CREATE TABLE IF NOT EXISTS uptime_maintenance_window_monitors (
    window_id  UUID NOT NULL REFERENCES uptime_maintenance_windows(id) ON DELETE CASCADE,
    monitor_id UUID NOT NULL REFERENCES uptime_monitors(id) ON DELETE CASCADE,
    PRIMARY KEY (window_id, monitor_id)
);
CREATE INDEX IF NOT EXISTS idx_uptime_maintenance_window_monitors_monitor ON uptime_maintenance_window_monitors (monitor_id);
