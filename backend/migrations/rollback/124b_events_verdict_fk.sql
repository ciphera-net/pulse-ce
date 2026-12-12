-- Rollback 124b: drop the foreign key and its index.
--
-- This is the safe half of the 124 rollback: it removes the referential guarantee and the index,
-- and leaves every recorded conviction in place and every read still filtering on it. Nothing
-- becomes visible again, and nothing is lost. Run this on its own if the FK itself is the problem
-- (a lock, a load-test artefact); run 124a as well only if the whole mechanism is being abandoned.

SET lock_timeout = '5s';
ALTER TABLE events DROP CONSTRAINT IF EXISTS events_cerberus_verdict_id_fkey;
DROP INDEX IF EXISTS idx_events_cerberus_verdict;
