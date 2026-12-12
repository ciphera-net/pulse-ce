-- The Journeys tab's tables on ClickHouse (PUL-17, Phase 2 of the one-transactional / one-analytical
-- split). Applied idempotently by chjourneys.ApplySchema at pulse-backend boot, as the journeys
-- writer identity — every statement is CREATE ... IF NOT EXISTS, the convention internal/cdc and
-- internal/analytics/daystate already follow for their own schema files.
--
-- Design + as-built: an internal note
--
-- ═══ What these hold ═══
--
-- Every site's Journeys, and their only store: the rows Postgres `session_flows` / `path_transitions`
-- (migration 046) held until they were retired on 11-10-2026 (migration 235 drops them), written by
-- the producer (internal/journeys.FlowAggregator, RebuildRange) from each computed day
-- (database.ComputeJourneyDay), one site-local day at a time. Nothing here is derived from
-- pulse.events by ClickHouse itself: the grouping stays in Go (database.groupJourneyDay).
--
-- ═══ Why a generation pointer, not "latest row wins" ═══
--
-- A day is REPLACED, not upserted: a rebuild (ReplaceFlowDay) rewrites a day after a page-rule
-- change regrouped its paths or a session was convicted, and a reset empties every day. A
-- replaced day can hold FEWER keys than before (a session since convicted, a path folded into its
-- learned parent), and a ReplacingMergeTree keyed on the row would keep the old keys forever,
-- because nothing in the new write shares them. So journey_flows / journey_transitions carry
-- `generation` in their sorting key and are an append-only history of every write; journey_days is
-- the one atomic pointer naming each (site, day)'s live generation. It is written LAST, after every
-- data row of its generation is committed, so a reader that pins the pointer first can never see a
-- generation that is only partly written. The same shape as day-state's ds_meta (daystate/schema.sql).
--
-- `version` orders competing pointer rows for one (site, day) and is separate from `generation`
-- (the id the data rows carry): the writer uses max(the write instant, the day's newest version + 1),
-- so the newest write wins whatever the replicas' clocks say. (The one-time copy of the Postgres
-- history, 10-10-2026, stamped each copied day with its Postgres completion instant instead.)
--
-- `deleted = 1` is a tombstone: the day was replaced by nothing (a rebuild down to zero sessions,
-- or a reset). Readers keep only `deleted = 0` after FINAL. Superseded generations and tombstoned
-- days' data rows are physically removed by chjourneys.Store.GCSuperseded (daily, from the
-- retention purger), never relied upon to vanish by themselves.

CREATE TABLE IF NOT EXISTS journey_days
(
    site_id      UUID,
    day          Date,
    generation   UInt64,
    version      UInt64,
    deleted      UInt8,
    sessions     UInt32,
    transitions  UInt32,
    written_at   DateTime64(6, 'UTC')
)
ENGINE = ReplacingMergeTree(version)
PARTITION BY toYYYYMM(day)
ORDER BY (site_id, day);

-- journey_flows: one row per session (the retired session_flows, column for column). page_sequence is the stored (capped at
-- database.JourneyMaxPageSequence) sequence the filtered Sankey derives transitions from;
-- referrer/country/device_type are the per-session values the journeys filters match
-- (database.JourneyFilterDimensions), Nullable where a session may have none.
CREATE TABLE IF NOT EXISTS journey_flows
(
    site_id           UUID,
    flow_date         Date,
    generation        UInt64,
    session_id        String,
    page_sequence     Array(String),
    entry_path        String,
    exit_path         String,
    pageviews         UInt32,
    duration_seconds  Nullable(Float64),
    referrer          Nullable(String),
    country           Nullable(String),
    device_type       Nullable(String)
)
ENGINE = MergeTree
PARTITION BY toYYYYMM(flow_date)
ORDER BY (site_id, flow_date, generation, session_id);

-- journey_transitions: the retired path_transitions, column for column — the unfiltered Sankey's pre-aggregated
-- (from_path, to_path, step_index) session counts per day.
CREATE TABLE IF NOT EXISTS journey_transitions
(
    site_id          UUID,
    transition_date  Date,
    generation       UInt64,
    step_index       UInt8,
    from_path        String,
    to_path          String,
    session_count    UInt32
)
ENGINE = MergeTree
PARTITION BY toYYYYMM(transition_date)
ORDER BY (site_id, transition_date, generation, step_index, from_path, to_path);
