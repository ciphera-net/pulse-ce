-- * Whether the finer Search Console tables (migration 294, gsc_totals and gsc_rows) reach back to the start of the
-- * plan's window (the Search page's rebuild, 04-12-2026; an internal note).
-- * The sync fills them newest first, as many older months as a pass has time for. While this is false the connection
-- * is due at every pass of the sync (every 6 hours, at most once an hour) instead of once a day, so a first fill, or a
-- * longer window after an upgrade, completes within a pass or two. Each pass sets it from that day's plan: a longer
-- * window makes it false again.

-- The column locks `gsc_connections` briefly (a constant default is a catalog change): bounded, as every migration
-- since 214.
SET lock_timeout = '5s';

ALTER TABLE gsc_connections ADD COLUMN gsc_fine_complete BOOLEAN NOT NULL DEFAULT false;
