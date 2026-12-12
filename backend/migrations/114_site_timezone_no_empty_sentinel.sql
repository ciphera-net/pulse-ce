-- Migration 114: remove the empty-string sentinel from sites.timezone
--
-- `timezone` is nullable with DEFAULT 'UTC', yet the API stored '' for "not set":
-- the create handler passed the client's value through unvalidated when empty, and
-- the update handler assigned req.Timezone unconditionally while every sibling
-- field in the same struct used a merge-fallback. So saving any settings tab that
-- does not resend the timezone silently blanked it.
--
-- Every consumer translates '' to UTC, so at read time '' and 'UTC' behave
-- identically. That is exactly what made this invisible — and it is not harmless,
-- because daily_stats rows are bucketed by the timezone in force WHEN THE ROW WAS
-- WRITTEN and nothing ever recomputes them.
--
-- Measured on production 07-08-2026: ciphera.net's timezone was blanked on
-- 2026-07-12. Its daily_stats rows written before that are Europe/Brussels day
-- buckets; every read since interprets them as UTC days. 45 of 98 days disagreed
-- with the aggregate shown beside them, in both directions, netting to roughly
-- zero — the signature of a two-hour day-boundary shift rather than a different
-- population of events. See an internal note
--
-- Two production rows carry the sentinel (ciphera.net, pulse.ciphera.net).
--
-- 'UTC' is chosen deliberately over a real regional zone: it is the column's own
-- declared DEFAULT and exactly what the code already falls back to, so this
-- normalisation changes NO current behaviour and no displayed figure. Whether
-- those two sites should instead be Europe/Brussels — as the account's five other
-- sites are — is a product decision that changes what customers see, and is left
-- to a human.
--
-- The whole migration runs in one transaction (cmd/migrate wraps each file), so
-- the backfill and the constraint cannot land apart.

UPDATE sites SET timezone = 'UTC' WHERE timezone IS NULL OR timezone = '';

ALTER TABLE sites ALTER COLUMN timezone SET DEFAULT 'UTC';
ALTER TABLE sites ALTER COLUMN timezone SET NOT NULL;

-- NOT NULL alone would not have prevented this: the sentinel was '', not NULL.
ALTER TABLE sites
    ADD CONSTRAINT sites_timezone_not_empty CHECK (timezone <> '');
