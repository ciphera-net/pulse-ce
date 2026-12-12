-- Rollback 128: drop the per-site honeypot prefix.
--
-- Safe: the global prefix keeps working and the per-site rule simply stops existing. The values
-- are lost, so any site that had one gets a new one if the column comes back — which is harmless,
-- because a honeypot prefix is a secret whose only property is that nothing legitimate reports it.

SET lock_timeout = '5s';
ALTER TABLE sites DROP COLUMN IF EXISTS honeypot_prefix;
