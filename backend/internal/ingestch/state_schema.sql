-- pulse.ingest_state — Phase 4 step 3 (an internal note §4A.3,
-- §4A.9): the ingest writer's freshness signal, one row per (target, pod), rewritten about every
-- second by each running lane (ingestch.Lane):
--
--   acked_through  every batch this pod formed before this instant has been acknowledged by
--                  ClickHouse, and so has every batch in ingest_spool (any pod's) — strictly below the
--                  oldest unacknowledged version (nanoseconds, so it is also the lsn domain of the
--                  dirty markers);
--   live           1 while the lane runs; 0 on the row a graceful stop writes last, so a stopped pod
--                  stops holding the watermark back at once instead of after the freshness window;
--   updated_at     when the row was written (the version: the newest row per key wins).
--
-- Readers (chdash.Client.IngestWatermarkFor) take min(acked_through) over the live pods whose newest
-- row is fresher than 30 s. 🔴 target is part of the key: the shadow writes 'events_shadow', which no
-- reader waits on; readers wait on 'events', written only after the cut (step 7).
--
-- One day of TTL: a pod's row older than that is a pod long gone. Applied idempotently by
-- Writer.ApplyStateSchema as the WRITE identity (grant: INSERT, CREATE TABLE).
CREATE TABLE IF NOT EXISTS ingest_state
(
    target        LowCardinality(String),
    pod           String,
    acked_through DateTime64(9, 'UTC'),
    live          UInt8,
    updated_at    DateTime64(9, 'UTC')
)
ENGINE = ReplacingMergeTree(updated_at)
ORDER BY (target, pod)
TTL toDateTime(updated_at) + INTERVAL 1 DAY;
