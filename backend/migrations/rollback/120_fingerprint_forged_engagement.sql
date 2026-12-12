-- Rollback 120: drop the forged-engagement counters.
--
-- Safe to run: these columns are pure derived state, rebuilt from `events` on every rollup by
-- RollupFingerprintReputation. Dropping them loses no source data. The forged-engagement
-- promotion path stops firing, which returns the detector to its 08-08 behaviour — where
-- forged engagement is an unconditional bypass.

ALTER TABLE fingerprint_reputation
    DROP COLUMN IF EXISTS scrolled_sessions,
    DROP COLUMN IF EXISTS duration_sessions,
    DROP COLUMN IF EXISTS distinct_durations,
    DROP COLUMN IF EXISTS mismatch_sessions;
