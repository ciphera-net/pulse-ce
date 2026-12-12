-- The same signal column on quarantined_events, so the quarantine round trip stays lossless.
--
-- Migration 118 made the round trip lossless for everything that existed then; a column added to
-- `events` and not to this table silently loses its value on the way into quarantine and cannot
-- bring it back on a restore. That is not hypothetical — it is why quarantined_events.raw_path is
-- NULL on all 14,425 rows written before the writer was rebuilt from the column registry.
--
-- The registry's schema guard covers both tables, so the pair cannot drift again by accident; this
-- file is the half that makes the guard satisfiable.

SET lock_timeout = '5s';

ALTER TABLE quarantined_events ADD COLUMN IF NOT EXISTS human_signals SMALLINT;
