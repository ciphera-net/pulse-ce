-- 271_barry_memory_settings.sql — Analyst's memories switch, one row per site (PUL-78; rulings 14-11-2026, plan
-- an internal note Log): the team's notes became MEMORIES, which Analyst saves
-- by itself from what people tell it once someone has turned them on. Per site, and everyone with Analyst may turn
-- them on or off.
--
-- enabled              TRUE: Analyst saves what people tell it about the site. FALSE: turned off in Site Settings,
--                      so Analyst neither saves nor asks. NULL, or no row: nobody has decided, so the first time
--                      someone says something worth keeping Analyst asks them to turn memories on.
-- offer_snoozed_until  someone answered that ask with Not now: Analyst does not ask again on this site until then
--                      (30 days). Cleared when the switch is set either way.
--
-- The memories themselves stay in barry_notes (267; the table keeps its name). Like them, this row is kept when the
-- site's analytics are reset and goes with the site.
--
-- LOCK: one new table. Its REFERENCES sites takes a brief SHARE ROW EXCLUSIVE lock on sites, bounded by the
-- lock_timeout below.
--
-- OWNER: the migrating role (pulse_owner in production); pulse-backend's runtime credential gets SELECT, INSERT,
-- UPDATE and DELETE from pulse_owner's default privileges on public tables. No grant of its own.
--
-- ROLLBACK: rollback/271_rollback_barry_memory_settings.sql (the binary reverted first).

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS barry_memory_settings (
    site_id             UUID        PRIMARY KEY REFERENCES sites (id) ON DELETE CASCADE,
    enabled             BOOLEAN,
    offer_snoozed_until TIMESTAMPTZ,
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);
