-- 251_integration_stop_and_ready_facts.sql — what Wave 1's integration emails state (plan
-- an internal note, "Wave 1 producers: the build"; iris
-- pulse.site_integration_stopped.v1 and pulse.site_integration_ready.v1).
--
--   failure_kind     (Search Console, Bing, bunny.net) the cause of the connection's last failure: 'auth' when the
--                    provider refused the credentials (Google's token refresh failed, Bing or bunny.net rejected the
--                    key), 'other' for anything else (an unreadable stored key, a fetch that failed). NULL once it
--                    syncs again. The email says "key rejected" only for 'auth'.
--   parked_at        (bunny.net) when the connection was parked in 'error'. Search Console and Bing keep it in
--                    last_attempt_at, which stops moving once they stop retrying; bunny.net recorded no instant.
--   first_synced_at  (Bing, bunny.net) when the connection's first sync completed: the "data is in Pulse" email.
--                    Search Console's is gsc_daily_backfilled_at. A Bing reconnect resets it (the row is reused).
--
-- Backfill: a connection that has synced gets first_synced_at = its created_at, the closest instant recorded and old
-- enough that no existing connection reads as newly ready. A bunny.net row already in 'error' gets parked_at = NOW()
-- (none in production, 06-11-2026); every email also has a floor that keeps anything before Wave 1 out.
--
-- LOCK: nullable ADD COLUMNs are catalogue changes (no rewrite); a CHECK on a new nullable column validates nothing
-- old. The tables hold a row per connected site (3, 3 and 1 in production, 06-11-2026).
--
-- ROLLBACK: rollback/251_rollback_integration_stop_and_ready_facts.sql (the binary reverted first).

SET lock_timeout = '5s';

ALTER TABLE gsc_connections   ADD COLUMN IF NOT EXISTS failure_kind TEXT CHECK (failure_kind IN ('auth', 'other'));
ALTER TABLE bing_connections  ADD COLUMN IF NOT EXISTS failure_kind TEXT CHECK (failure_kind IN ('auth', 'other'));
ALTER TABLE bunny_connections ADD COLUMN IF NOT EXISTS failure_kind TEXT CHECK (failure_kind IN ('auth', 'other'));
ALTER TABLE bunny_connections ADD COLUMN IF NOT EXISTS parked_at TIMESTAMPTZ;
ALTER TABLE bing_connections  ADD COLUMN IF NOT EXISTS first_synced_at TIMESTAMPTZ;
ALTER TABLE bunny_connections ADD COLUMN IF NOT EXISTS first_synced_at TIMESTAMPTZ;

UPDATE bing_connections  SET first_synced_at = created_at WHERE first_synced_at IS NULL AND last_synced_at IS NOT NULL;
UPDATE bunny_connections SET first_synced_at = created_at WHERE first_synced_at IS NULL AND last_synced_at IS NOT NULL;
UPDATE bunny_connections SET parked_at = NOW() WHERE status = 'error' AND parked_at IS NULL;
