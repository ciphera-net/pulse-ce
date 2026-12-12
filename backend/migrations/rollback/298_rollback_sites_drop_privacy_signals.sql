-- Rollback of 298_sites_drop_privacy_signals.sql: respect_dnt and respect_gpc come back with migration 205's type and
-- default (true for both). The values the sites held before are not restored. Revert the binary first only if it
-- should read the columns again (since pulse-backend#1474 it does not).

SET LOCAL lock_timeout = '5s';

ALTER TABLE IF EXISTS sites
    ADD COLUMN IF NOT EXISTS respect_dnt BOOLEAN NOT NULL DEFAULT true,
    ADD COLUMN IF NOT EXISTS respect_gpc BOOLEAN NOT NULL DEFAULT true;
