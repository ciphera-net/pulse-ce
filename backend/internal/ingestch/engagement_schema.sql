-- pulse.event_engagement — Phase 4 step 4 (an internal note §4A.4,
-- §4A.10): engagement beacons as rows of their own, so an event row is written once and never again.
-- Applied idempotently by ingestch.Writer (ApplyTargetSchema) on boot and on the first insert after a
-- failed apply, as pulse_backend_writer — the convention events_shadow, page_daily and journey_*
-- follow. IF NOT EXISTS.
--
-- One row per (engagement-buffer flush, event row the flush's Postgres UPDATE touched): the measures
-- of the beacons merged in memory for that flush (internal/engagementbuffer), never the row's value
-- after the UPDATE — an insert-only log of what each flush applied. AggregatingMergeTree folds the
-- rows of one event with max() per measure on every merge, and every reader reads it with FINAL
-- (internal/analytics/chevents), which applies the same max() to rows not merged yet. max() is
-- associative, commutative and idempotent, so beacon order, two pods writing one event at once, and
-- a replay from ingest_spool all give the same answer — the property Postgres' GREATEST UPDATE had.
-- NULL is "not reported": max() skips it and returns NULL only when every row is NULL, as GREATEST
-- leaves a NULL column alone.
--
-- KEY: (site_id, event_ts, event_id) is the event row's own sort key (pulse.events and events_shadow:
-- ORDER BY (site_id, timestamp, id)). event_ts is the event's `timestamp`, exact to the microsecond,
-- taken from Postgres (UPDATE … RETURNING) — so the join is on the whole key, both scans read in that
-- order, and two event rows that share an id (Postgres' key is (id, timestamp)) keep their own
-- measures. PARTITION BY toYYYYMM(event_ts), as the event tables: an engagement row lives in its
-- event's partition, and do_not_merge_across_partitions_select_final stays exact.
--
-- human_signals (25/26-11-2026, tracker 1.11.0, Cerberus v2 rule 8): the `hs` bits the engagement reports
-- carried, folded with groupBitOr, which is associative, commutative and idempotent like max(), and skips
-- NULL like it. NULL is "no report carried hs" (an older script), never "no bits". On production the
-- column was ADDED BY HAND before the writer that fills it deployed, since IF NOT EXISTS above never
-- alters an existing table:
--   ALTER TABLE pulse.event_engagement ADD COLUMN IF NOT EXISTS
--     human_signals SimpleAggregateFunction(groupBitOr, Nullable(Int16)) AFTER engaged_duration
-- The backup's day detector hashes every column of this table (ch_tables …:event_ts:*), so the column
-- changed every archived day's detector once and the next nightly run exported every day again.
--
-- _version: the flush's formation instant in nanoseconds (max), for forensics and replay identity;
-- no reader needs it. non_replicated_deduplication_window = 1000: each insert carries
-- insert_deduplication_token, as on events_shadow (a solo replay is not even written twice; a
-- coalesced one is, and max() makes that harmless).
CREATE TABLE IF NOT EXISTS event_engagement
(
    site_id           UUID,
    event_ts          DateTime64(6, 'UTC'),
    event_id          UUID,
    duration          SimpleAggregateFunction(max, Nullable(Float64)),
    scroll_depth      SimpleAggregateFunction(max, Nullable(Int16)),
    visible_duration  SimpleAggregateFunction(max, Nullable(Float64)),
    engaged_duration  SimpleAggregateFunction(max, Nullable(Float64)),
    human_signals     SimpleAggregateFunction(groupBitOr, Nullable(Int16)),
    _version          SimpleAggregateFunction(max, UInt64)
)
ENGINE = AggregatingMergeTree
PARTITION BY toYYYYMM(event_ts)
ORDER BY (site_id, event_ts, event_id)
SETTINGS non_replicated_deduplication_window = 1000;
