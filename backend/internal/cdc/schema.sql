-- ClickHouse pulse.events and its companions (PULSE-236). Applied idempotently by
-- internal/cdc.ApplySchema — on every cmd/pulse-cdc start until pulse-cdc was retired
-- (Phase 4 §4A.15), by cmd/clickhouse-schema since — every statement is IF NOT EXISTS,
-- so this file is safe to re-run against a database that already has it. Since the
-- ingest cut pulse.events is written directly (internal/ingestch, internal/eventstore)
-- with nanosecond versions and conviction_holds by internal/holdsmirror. pulse-cdc's
-- watermark table is not here any more (Phase 4 step 8): nothing in production reads or
-- writes it, and the suites that load fixtures the pre-cut way create their own copy
-- (internal/cdc/precut).
--
-- Column order, names and nullability mirror public.events exactly (measured
-- against a real migrated database, not assumed — see
-- internal/cdc/columns.go, whose registry this file is checked against by
-- TestSchemaMatchesColumnRegistry). `properties` is the one deliberate type
-- departure: it holds the jsonb column's TEXT representation verbatim
-- (String, not a native JSON/Map type), because the CDC consumer's job is
-- faithful replication, not a schema opinion about a column every query in
-- this programme reads as an opaque blob today.
--
-- _version/_deleted and ReplacingMergeTree: Postgres rows are updated in
-- place (engagement beacons, Cerberus verdicts) and deleted/re-inserted
-- (quarantine moves, erasure, restores) — never append-only. ReplacingMergeTree
-- keyed on (_version, _deleted) is the one engine that lets a later write for
-- the same sorting-key row supersede an earlier one without the consumer
-- driving an UPDATE/DELETE against ClickHouse, which the native protocol does
-- not support as a synchronous, row-level operation the way Postgres does.
-- _version is the replication LSN of the change (monotonic within one
-- Postgres timeline, see internal/cdc/pipeline.go) so two writers can never
-- race it. A reader MUST query `FINAL` (or pre-aggregate past `_deleted`) to
-- see the current state — a plain SELECT sees every physical version until a
-- background merge coalesces them.
--
-- PARTITION BY toYYYYMM(timestamp), ORDER BY (site_id, timestamp, id):
-- `timestamp` and `site_id` never change for a given `id` (enforced by
-- design, not by a constraint — see the publication migration's comment), so
-- every version of one logical row always shares one partition and one
-- position in the sorting key, which is the precondition ReplacingMergeTree
-- needs to ever consider two parts the "same" row.

-- The target database itself (CLICKHOUSE_DATABASE, default "pulse") is created
-- by ConnectClickHouse before this file ever runs, against a bootstrap
-- connection scoped to "default" — not here, because every statement below
-- runs against a connection already scoped to that database (Auth.Database),
-- and hardcoding its name in this file would make CLICKHOUSE_DATABASE a lie
-- for every test that sets it to anything else. See clickhouse.go's
-- ensureDatabase.

CREATE TABLE IF NOT EXISTS events
(
    id                   UUID,
    site_id              UUID,
    session_id           String,
    event_name           String,
    path                 String,
    referrer             Nullable(String),
    country              Nullable(String),
    city                 Nullable(String),
    region               Nullable(String),
    device_type          String,
    screen_resolution    Nullable(String),
    browser              Nullable(String),
    os                   Nullable(String),
    timestamp            DateTime64(6, 'UTC'),
    created_at           Nullable(DateTime64(6, 'UTC')),
    utm_source           Nullable(String),
    utm_medium           Nullable(String),
    utm_campaign         Nullable(String),
    utm_term             Nullable(String),
    utm_content          Nullable(String),
    properties           Nullable(String),
    duration             Nullable(Float64),
    language             Nullable(String),
    timezone             Nullable(String),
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
ORDER BY (site_id, timestamp, id);

-- ds_dirty: per-(site, 15-minute UTC bucket) dirty markers for the per-day
-- state builder (PULSE-260, an internal note
-- multiday-design.md §4.1/§4.2). Written by this package's flush loop
-- (internal/cdc/replication.go, behind CDC_DIRTY_MARKERS=on; off by default
-- and byte-identical to today's behaviour) for every applied row — insert,
-- update and DELETE tombstone alike — before the watermark advances: a
-- day's per-day state is current iff no marker for one of its buckets is
-- newer than the commit LSN the state was built at.
--
-- 15 minutes because every current IANA UTC offset is a multiple of 15
-- minutes, so one bucket always lies inside exactly one site-local day
-- regardless of that site's timezone — the writer needs no timezone at all.
--
-- ReplacingMergeTree(lsn): several markers for the same (site_id, bucket)
-- — across different flushes, or several rows in one flush landing in the
-- same bucket (deduplicated at write time to one row per flush; see
-- WriteDirtyMarkers) — collapse on merge to the row with the highest lsn.
-- The read side never needs to force that merge: it reads max(lsn) grouped
-- by (site_id, bucket), which is correct over the raw, unmerged rows too.
CREATE TABLE IF NOT EXISTS ds_dirty
(
    site_id UUID,
    bucket  DateTime('UTC'),
    lsn     UInt64
)
ENGINE = ReplacingMergeTree(lsn)
ORDER BY (site_id, bucket);

-- conviction_holds: the ClickHouse copy of public.cerberus_session_holds (migration 228; design
-- an internal note §4). One row per convicted
-- session: the session has at least one events row with cerberus_verdict_id set. Written by this
-- package's flush loop in the SAME flush as the event rows of the same transactions, before the
-- watermark (holds.go), so pulse.events' marks and these holds always agree at a watermark — the
-- drift check (HoldsDriftSQL) relies on exactly that.
--
-- ReplacingMergeTree(_version, _deleted) like events: _version is the change's WAL position, a
-- DELETE is a _deleted = 1 tombstone, and a reader queries FINAL with `_deleted = 0`. ORDER BY
-- (site_id, session_id) is the Postgres primary key, which never changes for a hold, so every
-- version of one hold shares one sorting-key position. No partitioning: ~31k rows.
--
-- Read side (design §6, a later change): analytics reads anti-join it per site, which the sorting
-- key serves. The dashboard user reads it through its existing SELECT on pulse.*.
CREATE TABLE IF NOT EXISTS conviction_holds
(
    site_id     UUID,
    session_id  String,
    verdict_id  UUID,
    first_at    DateTime64(6, 'UTC'),
    last_at     DateTime64(6, 'UTC'),
    held_since  DateTime64(6, 'UTC'),
    _version    UInt64,
    _deleted    UInt8
)
ENGINE = ReplacingMergeTree(_version, _deleted)
ORDER BY (site_id, session_id);
