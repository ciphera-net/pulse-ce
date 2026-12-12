-- 250_bing_sync_retries.sql — Bing retries a passing failure before it asks for a reconnect
-- (internal/bing/syncer.go; plan an internal note, "Phase 5 build order",
-- step 1a).
--
-- Until now every failed Bing pass parked the connection in 'error', and ListBingConnectionsDueSync never lists a
-- parked row: a passing 5xx at Bing stopped the sync for good, and only a reconnect started it again (while the
-- partial-write message told the customer "The sync will retry"). Search Console retries five times on a backoff of
-- 1, 2, 4, 8 and 16 hours first; Bing now does the same, with the same two columns:
--   retry_count      consecutive failed passes; a failure only the user can fix (a rejected or unreadable key)
--                    sets it straight to the limit, so it is not retried. A success or a reconnect resets it.
--   last_attempt_at  when the last pass ran; the backoff counts from it.
-- A connection is "stopped" (needs the user) when status = 'error' AND retry_count >= 5.
--
-- LOCK: ADD COLUMN with a constant default and a nullable one are catalogue changes (no rewrite) on PostgreSQL 11+;
-- the table holds a row per connected site (2 in production, 05-11-2026).
--
-- ROLLBACK: rollback/250_rollback_bing_sync_retries.sql (the binary reverted first).

SET lock_timeout = '5s';

ALTER TABLE bing_connections ADD COLUMN IF NOT EXISTS retry_count INT NOT NULL DEFAULT 0;
ALTER TABLE bing_connections ADD COLUMN IF NOT EXISTS last_attempt_at TIMESTAMPTZ;
