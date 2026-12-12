-- Rollback 122: remove the decision ledger and the restore tombstones.
--
-- ⚠️ THIS DISCARDS EVIDENCE. Dropping cerberus_decisions destroys the only record of what the
-- detector decided and what it later withdrew, and dropping restored_at returns the system to a
-- state where a restore erases itself. Every false-positive figure becomes an estimate again.
--
-- The `excluded` backfill is NOT reverted. Setting 14,461 rows back to NULL would restore a bug
-- in which a restored event is invisible to the dashboard, to daily_stats and to the Public Read
-- API — the customer gets their traffic back and sees nothing. There is no version of that worth
-- rolling back to, and a rollback script is not the place to reintroduce a data-visibility fault.

DROP INDEX IF EXISTS idx_cerberus_decisions_rule;
DROP INDEX IF EXISTS idx_cerberus_decisions_session;
DROP INDEX IF EXISTS idx_cerberus_decisions_site_time;
DROP TABLE IF EXISTS cerberus_decisions;

DROP INDEX IF EXISTS idx_quarantine_live;
ALTER TABLE quarantined_events DROP COLUMN IF EXISTS restore_basis;
ALTER TABLE quarantined_events DROP COLUMN IF EXISTS restored_at;
