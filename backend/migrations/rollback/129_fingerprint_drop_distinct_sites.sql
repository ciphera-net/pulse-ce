-- Rollback 129: re-add the cross-tenant counter.
--
-- ⚠️ THINK BEFORE RUNNING THIS. The column it restores is a cross-tenant device-correlation counter
-- that no predicate reads, on a product whose published policy says it does not engage in
-- cross-site tracking. Re-adding it re-creates a data-minimisation failure and buys nothing: the
-- rollup will begin repopulating it, and still nothing will read it.
--
-- The data is NOT recoverable and does not need to be — the table is rebuilt from `events` on the
-- hourly rollup, and every row is at most 14 days old by construction.

SET lock_timeout = '5s';
ALTER TABLE fingerprint_reputation ADD COLUMN IF NOT EXISTS distinct_sites INTEGER;
