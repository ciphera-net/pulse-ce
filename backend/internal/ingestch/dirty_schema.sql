-- pulse.ds_dirty_shadow — Phase 4 step 3 (an internal note §4A.3,
-- §4A.9): the dirty markers of the SHADOW writer. Same shape and engine as pulse.ds_dirty (the per-day
-- state builder's invalidation signal, internal/analytics/daystate/schema.sql), one row per
-- (site_id, 15-minute UTC bucket) a batch touches, lsn = the batch's _version, written BEFORE the
-- batch's rows (ingestch.Writer.Insert).
--
-- 🔴 WHY A SHADOW TABLE AND NOT pulse.ds_dirty. ds_dirty's lsn is compared with ds_meta.built_lsn, a
-- CDC LSN (pulse-cdc's watermark, ~1e11) while pulse-cdc feeds pulse.events. A direct-write lsn is a
-- nanosecond _version (~1.8e18): written into ds_dirty before the cut, every day it touched would
-- read as dirty forever and be rebuilt on every scheduler pass — a change readers would see. So the
-- shadow writes here, nothing reads it but the shadow checks, and the writer's target for pulse.events
-- (step 7) writes ds_dirty itself, when the builder's watermark switches to the ingest one too.
--
-- 30 days of TTL: nothing builds from it; it exists to prove the markers cover every shadow row.
-- Applied idempotently by Writer.ApplySchema as the WRITE identity (grant: INSERT, CREATE TABLE).
CREATE TABLE IF NOT EXISTS ds_dirty_shadow
(
    site_id UUID,
    bucket  DateTime('UTC'),
    lsn     UInt64
)
ENGINE = ReplacingMergeTree(lsn)
ORDER BY (site_id, bucket)
TTL bucket + INTERVAL 30 DAY;
