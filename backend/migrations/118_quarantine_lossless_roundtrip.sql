-- Cerberus: make the quarantine round-trip LOSSLESS.
--
-- Quarantining an event moves the row from `events` to `quarantined_events`, and restoring it
-- moves it back. But `quarantined_events` had no column for five of `events`' columns —
-- raw_path, excluded, revenue, detection_score, is_datacenter — so those values were destroyed
-- at quarantine time and could never be restored. A wrongly-quarantined session was therefore
-- recoverable only in part, silently.
--
-- That matters most for the two newest columns: detection_score and is_datacenter are the
-- ingest evidence the delayed evaluator and the fingerprint sweep reason over, so an event that
-- passed through quarantine and back lost the very signals used to judge it — and any future
-- audit of "why was this quarantined" had no way to see what the engine actually saw.
-- `revenue` is the one with direct customer-money meaning; it is currently all-NULL in prod,
-- which is why the loss has not yet been felt.
--
-- All five are nullable with no default, so this is a metadata-only ADD COLUMN and propagates
-- to every partition of the RANGE-partitioned table.

ALTER TABLE quarantined_events ADD COLUMN IF NOT EXISTS raw_path        TEXT;
ALTER TABLE quarantined_events ADD COLUMN IF NOT EXISTS excluded        BOOLEAN;
ALTER TABLE quarantined_events ADD COLUMN IF NOT EXISTS revenue         NUMERIC;
ALTER TABLE quarantined_events ADD COLUMN IF NOT EXISTS detection_score SMALLINT;
ALTER TABLE quarantined_events ADD COLUMN IF NOT EXISTS is_datacenter   BOOLEAN;
