-- Rollback 114: restore sites.timezone to nullable, sentinel-tolerant
--
-- The backfill ('' -> 'UTC') is deliberately NOT reversed. It is not recoverable:
-- nothing recorded which rows held the sentinel, and reintroducing '' would only
-- restore the defect. The two values are read-equivalent anyway — every consumer
-- translates '' to UTC — so leaving them as 'UTC' changes no behaviour.

ALTER TABLE sites DROP CONSTRAINT IF EXISTS sites_timezone_not_empty;
ALTER TABLE sites ALTER COLUMN timezone DROP NOT NULL;
