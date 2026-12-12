-- Rollback 115: drop the persistent fingerprint reputation table.
--
-- Safe to drop: the table is a materialized rollup of the events table plus a sticky
-- action flag. It holds no source-of-truth data — dropping it only removes the cross-day
-- memory; the 24-hour Redis/SQL fingerprint sweeps continue to function.

DROP INDEX IF EXISTS idx_fp_reputation_last_seen;
DROP INDEX IF EXISTS idx_fp_reputation_action;
DROP TABLE IF EXISTS fingerprint_reputation;
