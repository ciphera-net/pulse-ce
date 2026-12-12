-- D4 contract step (17-08 funnels audit, approved): drop the three
-- columns nothing reads or writes any more.
--
-- ⚠️ Apply ONLY after the D4 code release (#311) is deployed — that release
-- removed every SELECT/INSERT/UPDATE touching these columns. Running this
-- under older code breaks every funnel and goal query (consumer before
-- producer, the same order as the #264 bunny_geo_data teardown).
--
-- funnels.conversion_window_*: the conversion window was structurally a no-op
-- (session identity resets at UTC midnight; a 30-day and a 1-hour window
-- measured byte-identical on prod) and the queries stopped reading it in the
-- window-removal release.
-- [26-08-2026 annotation, identity rebuild / migration 163: session identity
-- now resets at the SITE-LOCAL midnight, not UTC. The rationale above is
-- unchanged in substance — a conversion still cannot outlive one (now
-- site-local) day, so the window remains structurally dead; the scan
-- look-ahead widened to '26 hours' for the 25h DST fall-back day.]
--
-- goals.funnel_steps: written since the table was born ("for future funnel
-- view", migration 022) and read by nothing, ever.

ALTER TABLE funnels DROP COLUMN IF EXISTS conversion_window_value;
ALTER TABLE funnels DROP COLUMN IF EXISTS conversion_window_unit;
ALTER TABLE goals DROP COLUMN IF EXISTS funnel_steps;
