-- * How far back a connection's last complete full sync of the Search Console tables reached (gsc_data, gsc_countries,
-- * gsc_devices, gsc_daily): the first day of the plan's window it fetched. A daily pass fetches only the last days, and
-- * a full sync ran only when one was asked for: a first connection, a reset, a paid upgrade. A plan changed any other
-- * way (granted from the admin platform, for one) kept the window the connection had, so a team that connected on the
-- * free plan kept its 6 months on a 16-month plan. Each pass now compares this day with the window of the team's plan
-- * that day and syncs in full when the window reaches further back, whatever changed the plan.
-- *
-- * Existing connections start from the oldest day their daily totals hold: one whose history reaches its window's start
-- * is left as it is, and one whose history is shorter than its window syncs in full once (Google then says whether it
-- * has older days), after which this day is the window's start. NULL: no full sync recorded, so the next pass is one.

-- The column locks gsc_connections briefly: bounded, as every migration since 214, so a busy table makes this fail and
-- retry rather than queue every query behind it.
SET lock_timeout = '5s';

ALTER TABLE gsc_connections ADD COLUMN gsc_window_from DATE;

UPDATE gsc_connections c
   SET gsc_window_from = (SELECT min(d.date) FROM gsc_daily d WHERE d.site_id = c.site_id);
