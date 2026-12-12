-- Rollback 127d: drop quarantined_events.referrer_source.
--
-- ⚠️ For ua_class specifically, read this first. That column is BACKFILLED from raw_ua, and once
-- the raw strings are scrubbed it becomes the only record of what class each convicted row was —
-- the only substrate on which the classifier can be validated or the declared-crawler
-- zero-false-positive measurement recomputed. Dropping it after a scrub destroys evidence that
-- cannot be rebuilt.

SET lock_timeout = '5s';
ALTER TABLE quarantined_events DROP COLUMN IF EXISTS referrer_source;
