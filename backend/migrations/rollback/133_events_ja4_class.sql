-- Rollback for 133 — drop events.ja4_class.
--
-- Safe and complete: the column is additive, nullable, has no default, no index, no constraint and
-- no consumer that convicts on it. Nothing was backfilled, so nothing pre-existing is lost.
--
-- What IS lost is every observation made while it was live, and that loss is not recoverable — the
-- raw CDN-JA4 header is never persisted anywhere by design, so the class cannot be re-derived from
-- stored data. Re-applying 133 starts the population from empty. If the intent is to stop the
-- signal rather than to erase it, unset the derivation instead of dropping the column.

-- ⚠️ BOTH TABLES, AND THE APPLICATION MUST GO FIRST. The INSERT for both is generated from the
-- column registry, so dropping these while a build carrying the registry entry is still serving
-- traffic breaks ingest AND quarantine immediately. Roll the application back before this file.

SET lock_timeout = '5s';

ALTER TABLE events DROP COLUMN IF EXISTS ja4_class;
ALTER TABLE quarantined_events DROP COLUMN IF EXISTS ja4_class;
