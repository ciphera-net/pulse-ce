-- Rollback 117: drop the positive-bot-signal counter.
-- NOTE: rolling this back restores the precision-inverted promotion rule (zero engagement +
-- volume alone), which is known to promote real-user fingerprints. Prefer disabling the sweep
-- over rolling this back.
ALTER TABLE fingerprint_reputation DROP COLUMN IF EXISTS bot_signal_sessions;
