-- human_signals: the client's `hs` interaction bitmask, persisted for the first time.
--
-- It is received at ingest today and written to NO path, so no backtest can recover what any
-- client reported. That is one of the two self-inflicted blind spots in the whole system: the one
-- client-interaction signal that exists is thrown away on arrival.
--
-- 🔑 SCORE ITS PRESENCE, NEVER ITS ABSENCE. script.js returns early on navigator.webdriver, so
-- bit 3 is always set on first-party traffic and `hs = 0` is unreachable from the official
-- tracker — which is exactly why the `zero_human_signals` rule has fired 0 times in 14,415
-- quarantines. A rule keyed on the absence of this bitmask is keyed on a stale script or a
-- third-party poster, not on a machine.
--
-- NULL and 0 are different facts and the column keeps them apart: NULL means the client sent no
-- `hs` at all (a stale cached script, the WordPress plugin, a third-party poster); 0 means the
-- client sent one and reported nothing.

SET lock_timeout = '5s';

ALTER TABLE events ADD COLUMN IF NOT EXISTS human_signals SMALLINT;
