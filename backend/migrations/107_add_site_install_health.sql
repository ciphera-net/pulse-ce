-- Migration 107: Install-health telemetry on sites
--
-- Adds two nullable timestamps so a broken/silent install becomes visible
-- (replacing the timestamp-less is_verified boolean, which is kept for
-- back-compat). Existing rows stay NULL -> interpreted as "never_installed"
-- until the first event lands. Strictly additive.
--
-- first_event_at / last_event_at are written per event-buffer FLUSH (one batched
-- UPDATE touching one row per active site per ~1s), never per event. Because
-- that write path is hot, it must NOT churn updated_at (a config-change
-- timestamp consumed elsewhere). The generic update_updated_at_column() trigger
-- bumps updated_at on ANY update, so sites gets its own trigger that bumps
-- updated_at only when a real config column changed — the activity columns are
-- excluded from the comparison. The shared function is left untouched for the
-- other five tables that use it.

ALTER TABLE sites ADD COLUMN IF NOT EXISTS first_event_at TIMESTAMPTZ;
ALTER TABLE sites ADD COLUMN IF NOT EXISTS last_event_at  TIMESTAMPTZ;

CREATE OR REPLACE FUNCTION sites_set_updated_at()
RETURNS TRIGGER AS $$
BEGIN
    -- Bump updated_at only if a column OTHER than the install-health telemetry
    -- changed. Comparing the two row images as jsonb with the activity columns
    -- (and updated_at itself) stripped tells us precisely whether any genuine
    -- config change occurred, so per-flush telemetry writes preserve updated_at.
    IF (to_jsonb(NEW) - 'first_event_at' - 'last_event_at' - 'updated_at')
       IS DISTINCT FROM
       (to_jsonb(OLD) - 'first_event_at' - 'last_event_at' - 'updated_at') THEN
        NEW.updated_at = NOW();
    ELSE
        NEW.updated_at = OLD.updated_at;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS update_sites_updated_at ON sites;
CREATE TRIGGER update_sites_updated_at BEFORE UPDATE ON sites
    FOR EACH ROW EXECUTE FUNCTION sites_set_updated_at();

-- Partial index to make the "sites gone dark" alerting sweep cheap: only rows
-- that have ever sent an event are candidates, and the sweep orders by age.
CREATE INDEX IF NOT EXISTS idx_sites_last_event_at
    ON sites (last_event_at)
    WHERE last_event_at IS NOT NULL AND deleted_at IS NULL;
