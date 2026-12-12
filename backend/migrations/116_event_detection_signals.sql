-- Cerberus: persist the ingest-time detection signals on each event so the delayed
-- evaluator can CORROBORATE before quarantining ambiguous traffic.
--
-- Why: "known-good referrer" (google.com) and "direct" traffic are the two hardest
-- families to classify — a Google-referred zero-engagement session is a scraper OR a real
-- bouncer, and only a corroborating signal tells them apart. These two columns carry the
-- Cerberus heuristic score and the datacenter-IP verdict computed at ingest (when they
-- would otherwise be lost) forward to the 60s delayed evaluation, so Fix 3/Fix 4 can gate
-- on evidence instead of a blanket rule. Both nullable: events ingested with bot filtering
-- off, or before this migration, simply carry NULL and are treated as un-corroborated.
--
-- ADD COLUMN with no default is metadata-only on Postgres 11+ and propagates to every
-- partition of the RANGE-partitioned events table.

ALTER TABLE events ADD COLUMN IF NOT EXISTS detection_score SMALLINT;
ALTER TABLE events ADD COLUMN IF NOT EXISTS is_datacenter   BOOLEAN;
