-- Rollback 119: remove the promotion expiry.
-- NOTE: without promoted_at a quarantine verdict becomes permanent again and can never be
-- re-tested against fresh evidence.
ALTER TABLE fingerprint_reputation DROP COLUMN IF EXISTS promoted_at;
