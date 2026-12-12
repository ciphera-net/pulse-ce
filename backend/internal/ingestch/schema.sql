-- pulse.events_shadow — Phase 4 step 2 (an internal note §4A.2,
-- §4A.6 step 1, §4A.8): the table the ingest path writes straight into ClickHouse, in the LEAN
-- layout (ruling 10-10-2026; measurements in 10-10-2026-filtered-long-ranges-to-clickhouse.md
-- §4.4). Applied idempotently by ingestch.Writer.ApplySchema on boot and on the first insert after a
-- failed apply, as pulse-backend's ClickHouse WRITE identity (pulse_backend_writer) — the convention
-- page_daily and journey_* already follow. Every statement is IF NOT EXISTS.
--
-- COLUMNS: the 35 columns of today's pulse.events (internal/cdc/schema.sql), same names, same
-- order, same nullability, so a value round-trips identically and a reader moves over by changing a
-- table name. Two kinds of type change, both measured on production (10-10-2026, 30 days, 7.88 M row
-- versions, uniqExact per column; the doc's §4A.8 carries the table):
--
--   LowCardinality — every dimension column with at most a few thousand distinct values: event_name
--   (44), device_type (3), country (228), region (2,053), browser (23), os (12), language (766),
--   timezone (446), referrer (820),
--   utm_source / utm_medium / utm_campaign / utm_term / utm_content (5–15). Nullable stays inside
--   (LowCardinality(Nullable(String))): NULL and '' remain different values, as today.
--
--   Kept as they are, measured: city (29,353 distinct, past the 8,192-key dictionary),
--   screen_resolution (162,728 — it carries viewport sizes), path (183,636), raw_referrer (4,692,
--   free text that grows with traffic), raw_path, properties, session_id and visitor_id (1.5–1.8 M),
--   the ids, and the small integers (LowCardinality on an Int16 is refused as suspicious and gains
--   nothing).
--
-- ENGAGEMENT COLUMNS (duration, visible_duration, scroll_depth, engaged_duration) and
-- cerberus_verdict_id are kept for now and are always NULL here: the ingest INSERT never writes them
-- (internal/database/eventcols.go, OwnerMetrics / OwnerPipeline), and nothing updates this table.
-- Engagement moves to pulse.event_engagement in step 4 (§4A.4) and convictions are holds (Phase 3);
-- the columns go when every reader reads those instead. The shadow comparison leaves them out.
--
-- The previous bot filter's signal columns (detection_score, ua_class, asn_class, referrer_source, signal_rev,
-- ja4_class) left this layout on 28-11-2026: nothing writes or reads them. A live table keeps them until they are
-- dropped by hand (IF NOT EXISTS never alters a table).
--
-- ReplacingMergeTree(_version, _deleted), PARTITION BY toYYYYMM(timestamp), ORDER BY
-- (site_id, timestamp, id): pulse.events' key, kept. `_version` is the batch's flush instant in
-- nanoseconds, assigned ONCE before the first attempt and carried into ingest_spool, so a replayed
-- row has the same key AND the same version and FINAL returns it once (§4A.2). A UUIDv7 id (step 1)
-- makes a by-id lookup a primary-key lookup on this key.
--
-- non_replicated_deduplication_window = 1000: each insert carries insert_deduplication_token (a hash
-- of its rows' ids and versions), so a retried identical insert is not written twice at all — the
-- belt to FINAL's braces. One node, no Keeper: the non-replicated window is the one that applies.
CREATE TABLE IF NOT EXISTS events_shadow
(
    id                   UUID,
    site_id              UUID,
    session_id           String,
    event_name           LowCardinality(String),
    path                 String,
    referrer             LowCardinality(Nullable(String)),
    country              LowCardinality(Nullable(String)),
    city                 Nullable(String),
    region               LowCardinality(Nullable(String)),
    device_type          LowCardinality(String),
    screen_resolution    Nullable(String),
    browser              LowCardinality(Nullable(String)),
    os                   LowCardinality(Nullable(String)),
    timestamp            DateTime64(6, 'UTC'),
    created_at           Nullable(DateTime64(6, 'UTC')),
    utm_source           LowCardinality(Nullable(String)),
    utm_medium           LowCardinality(Nullable(String)),
    utm_campaign         LowCardinality(Nullable(String)),
    utm_term             LowCardinality(Nullable(String)),
    utm_content          LowCardinality(Nullable(String)),
    properties           Nullable(String),
    duration             Nullable(Float64),
    language             LowCardinality(Nullable(String)),
    timezone             LowCardinality(Nullable(String)),
    scroll_depth         Nullable(Int16),
    visible_duration     Nullable(Float64),
    raw_referrer         Nullable(String),
    raw_path             Nullable(String),
    excluded             Nullable(Bool),
    revenue              Nullable(Decimal(12, 4)),
    is_datacenter        Nullable(Bool),
    cerberus_verdict_id  Nullable(UUID),
    human_signals        Nullable(Int16),
    visitor_id           Nullable(String),
    engaged_duration     Nullable(Float64),
    _version             UInt64,
    _deleted             UInt8
)
ENGINE = ReplacingMergeTree(_version, _deleted)
PARTITION BY toYYYYMM(timestamp)
ORDER BY (site_id, timestamp, id)
SETTINGS non_replicated_deduplication_window = 1000;
