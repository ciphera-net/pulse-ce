-- Per-day dashboard state (PULSE-260). Applied idempotently by daystate.ApplySchema —
-- every statement is CREATE ... IF NOT EXISTS, safe to re-run on every builder start, the
-- same convention internal/cdc/schema.sql already uses for the mirror itself.
--
-- Design: an internal note §4.1, §4.9a.
--
-- ═══ The generation pointer, and why every table below is NOT a "latest row wins" table ═══
--
-- ds_meta is the ONLY table where ReplacingMergeTree's own version-collapse is the mechanism
-- that decides what is "current": one row per (site_id, day), replaced by a higher `generation`
-- on every rebuild. Every OTHER table (ds_total, ds_bucket, ds_dim, ds_path, ds_campaign,
-- ds_goal) carries `generation` as part of its OWN sorting key, not just as a version column —
-- deliberately, because a rebuild can legitimately change WHICH keys exist for a day (a path
-- that disappears because its one visit was convicted must disappear from ds_path too, not
-- linger as a stale row ReplacingMergeTree never had a reason to replace, since nothing in the
-- new generation shares that key). So these tables are an append-only history of every
-- generation ever built; a reader always joins against ds_meta's CURRENT generation to pick the
-- live rows and ignore the rest. Old generations are garbage-collected (§4.1 "two tiers" below),
-- never relied upon to vanish by themselves.
--
-- ═══ Two tiers (§4.1) ═══
--
-- Days inside the settling horizon (today, yesterday, the day before — engagement finality is
-- 24h, plus the 26h appeal bound) are rebuilt often; their tables are partitioned by the HOUR
-- the build ran, so a scheduler can drop a whole superseded partition cheaply instead of
-- deleting rows one at a time. Settled days live in the month-partitioned tables (same name, no
-- suffix); a rare late rebuild there is garbage-collected with a lightweight DELETE of
-- superseded generations, not a partition drop. Moving a day from settling to settled, and
-- running that GC, is a scheduler concern (outside this package) — this schema just gives both
-- tiers somewhere to live.
--
-- Column shapes are identical between a table and its _settling twin; only PARTITION BY differs.

-- ds_meta: the one atomic pointer. generation is a unique build id (not the watermark LSN,
-- because a timezone or definition-hash change can force a rebuild at an unchanged LSN).
-- crossing_prev/crossing_next are the day-boundary session counts (§2.3) — under the Q2 ruling
-- (day-split visits) these are a DIAGNOSTIC the builder records, never a read-path gate: C1 holds
-- by construction once visits are cut at the site-local midnight (see build.go's doc comment).
CREATE TABLE IF NOT EXISTS ds_meta
(
    site_id            UUID,
    day                Date,
    generation         UInt64,
    built_lsn          UInt64,
    built_commit_time  DateTime64(6, 'UTC'),
    tz                 String,
    def_hash           String,
    crossing_prev      UInt32,
    crossing_next      UInt32,
    row_count          UInt64,
    built_at           DateTime64(6, 'UTC')
)
ENGINE = ReplacingMergeTree(generation)
PARTITION BY toYYYYMM(day)
ORDER BY (site_id, day);

CREATE TABLE IF NOT EXISTS ds_meta_settling
(
    site_id            UUID,
    day                Date,
    generation         UInt64,
    built_lsn          UInt64,
    built_commit_time  DateTime64(6, 'UTC'),
    tz                 String,
    def_hash           String,
    crossing_prev      UInt32,
    crossing_next      UInt32,
    row_count          UInt64,
    built_at           DateTime64(6, 'UTC')
)
ENGINE = ReplacingMergeTree(generation)
PARTITION BY toStartOfHour(built_at)
ORDER BY (site_id, day);

-- ds_total: the headline card's per-day state, PLUS scroll depth (§2.2 row 1 and row 8) — both
-- are whole-day additive scalars with no per-key breakdown, so they share one row per
-- (site, day, generation) rather than earning a ninth table. Every *_sum/*_n pair is a sum and
-- its own non-null count, NEVER a pre-divided average — the merge step divides Σ/Σ across the
-- days actually merged (design table's own "additive per day" column, read literally).
CREATE TABLE IF NOT EXISTS ds_total
(
    site_id                        UUID,
    day                            Date,
    generation                     UInt64,
    pageviews                      UInt64,
    visits                         UInt64,
    bounce_visits                  UInt64,
    duration_sum                   Float64,
    duration_measured_visits       UInt64,
    scroll_depth_sum               Float64,
    scroll_depth_measured_visits   UInt64,
    visible_duration_sum           Float64,
    visible_duration_measured_visits UInt64,
    scroll_25                      UInt64,
    scroll_50                      UInt64,
    scroll_75                      UInt64,
    scroll_100                     UInt64,
    scroll_sessions                UInt64,
    visitors                       AggregateFunction(uniqExact, String)
)
ENGINE = ReplacingMergeTree(generation)
PARTITION BY toYYYYMM(day)
ORDER BY (site_id, day, generation);

CREATE TABLE IF NOT EXISTS ds_total_settling
(
    site_id                        UUID,
    day                            Date,
    generation                     UInt64,
    pageviews                      UInt64,
    visits                         UInt64,
    bounce_visits                  UInt64,
    duration_sum                   Float64,
    duration_measured_visits       UInt64,
    scroll_depth_sum               Float64,
    scroll_depth_measured_visits   UInt64,
    visible_duration_sum           Float64,
    visible_duration_measured_visits UInt64,
    scroll_25                      UInt64,
    scroll_50                      UInt64,
    scroll_75                      UInt64,
    scroll_100                     UInt64,
    scroll_sessions                UInt64,
    visitors                       AggregateFunction(uniqExact, String),
    built_at_part                  DateTime64(6, 'UTC')
)
ENGINE = ReplacingMergeTree(generation)
PARTITION BY toStartOfHour(built_at_part)
ORDER BY (site_id, day, generation);

-- ds_bucket (hour rows, §4.1): a bucket lies inside exactly one day (§2.2 row 2), so there is
-- nothing to MERGE across days — each row already carries its own final numbers and the
-- "visitors = 0 implies visits IS NULL" rule baked in at build time (reproducing h_out/s_out's
-- own NULL rule, never a sentinel). A multi-day hour-series read is a plain UNION-and-sort of
-- the rows in range, like the day series reads ds_total.
CREATE TABLE IF NOT EXISTS ds_bucket
(
    site_id            UUID,
    day                Date,
    generation         UInt64,
    hour               DateTime64(6, 'UTC'),
    pageviews          UInt64,
    visitors           UInt64,
    visits             Nullable(Int64),
    bounce_rate        Nullable(Float64),
    avg_duration       Nullable(Float64),
    avg_scroll_depth   Nullable(Float64),
    avg_visible_duration Nullable(Float64)
)
ENGINE = ReplacingMergeTree(generation)
PARTITION BY toYYYYMM(day)
ORDER BY (site_id, day, generation, hour);

CREATE TABLE IF NOT EXISTS ds_bucket_settling
(
    site_id            UUID,
    day                Date,
    generation         UInt64,
    hour               DateTime64(6, 'UTC'),
    pageviews          UInt64,
    visitors           UInt64,
    visits             Nullable(Int64),
    bounce_rate        Nullable(Float64),
    avg_duration       Nullable(Float64),
    avg_scroll_depth   Nullable(Float64),
    avg_visible_duration Nullable(Float64),
    built_at_part      DateTime64(6, 'UTC')
)
ENGINE = ReplacingMergeTree(generation)
PARTITION BY toStartOfHour(built_at_part)
ORDER BY (site_id, day, generation, hour);

-- ds_dim: the 12 standard-dimension cards (referrer, channel, country, city, region, language,
-- timezone, browser, os, device, screen_resolution, language_group — `language_all` is the SAME
-- stored rows under dim='language', a read-side relabelling, not a 13th stored dimension).
-- `dim` is LowCardinality(String) — a dozen distinct values repeated over every site/day/key.
CREATE TABLE IF NOT EXISTS ds_dim
(
    site_id                   UUID,
    day                       Date,
    generation                UInt64,
    dim                       LowCardinality(String),
    value                     String,
    parent                    String,
    pageviews                 UInt64,
    visits                    UInt64,
    bounce_visits             UInt64,
    duration_sum              Float64,
    duration_measured_visits  UInt64,
    visitors                  AggregateFunction(uniqExact, String)
)
ENGINE = ReplacingMergeTree(generation)
PARTITION BY toYYYYMM(day)
ORDER BY (site_id, day, generation, dim, value, parent);

CREATE TABLE IF NOT EXISTS ds_dim_settling
(
    site_id                   UUID,
    day                       Date,
    generation                UInt64,
    dim                       LowCardinality(String),
    value                     String,
    parent                    String,
    pageviews                 UInt64,
    visits                    UInt64,
    bounce_visits             UInt64,
    duration_sum              Float64,
    duration_measured_visits  UInt64,
    visitors                  AggregateFunction(uniqExact, String),
    built_at_part             DateTime64(6, 'UTC')
)
ENGINE = ReplacingMergeTree(generation)
PARTITION BY toStartOfHour(built_at_part)
ORDER BY (site_id, day, generation, dim, value, parent);

-- ds_path: pages (`kind='page'`) and entry/exit (`kind='entry'|'exit'`) share one table —
-- same (site, day, path) grain, and `kind` only ever selects which additive columns a row's
-- card actually uses (pages: pageviews + the visit-derived pair; entry/exit: visits only, per
-- §2.2 rows 4-5). `visitors` is stored for EVERY row, unconditionally — "needed only for
-- candidates" in the design table describes a READ-TIME optimisation (merge the exact set only
-- for the paths that survive the additive-pageviews/visits candidate cut), not a build-time
-- omission: a day's own top-N is not the range's top-N, so the state must carry every path.
CREATE TABLE IF NOT EXISTS ds_path
(
    site_id                   UUID,
    day                       Date,
    generation                UInt64,
    kind                      Enum8('page' = 1, 'entry' = 2, 'exit' = 3),
    path                      String,
    pageviews                 UInt64,
    visits                    UInt64,
    bounce_visits             UInt64,
    duration_sum              Float64,
    duration_measured_visits  UInt64,
    visitors                  AggregateFunction(uniqExact, String)
)
ENGINE = ReplacingMergeTree(generation)
PARTITION BY toYYYYMM(day)
ORDER BY (site_id, day, generation, kind, path);

CREATE TABLE IF NOT EXISTS ds_path_settling
(
    site_id                   UUID,
    day                       Date,
    generation                UInt64,
    kind                      Enum8('page' = 1, 'entry' = 2, 'exit' = 3),
    path                      String,
    pageviews                 UInt64,
    visits                    UInt64,
    bounce_visits             UInt64,
    duration_sum              Float64,
    duration_measured_visits  UInt64,
    visitors                  AggregateFunction(uniqExact, String),
    built_at_part             DateTime64(6, 'UTC')
)
ENGINE = ReplacingMergeTree(generation)
PARTITION BY toStartOfHour(built_at_part)
ORDER BY (site_id, day, generation, kind, path);

-- ds_page: the Pages table's PER-PAGEVIEW columns (PULSE-236 B1, plan §9.1), which ds_path cannot
-- carry: ds_path's page rows hold the VISIT-level duration the dashboard card uses (whole visits
-- that touched the page), and its entry rows no bounce count. One row per (day, path) a pageview
-- landed on; `entry_bounce_visits` is the visits that ENTERED on the path and had one pageview
-- (0 for a path nobody entered on). Joined to ds_path at read time on (day, generation, path).
-- A separate table rather than ALTERed columns on ds_path because this schema is applied with
-- CREATE ... IF NOT EXISTS by a builder that exits when it fails, and `pulse_daystate` holds
-- CREATE TABLE on `ds_*` but not ALTER ADD COLUMN.
CREATE TABLE IF NOT EXISTS ds_page
(
    site_id              UUID,
    day                  Date,
    generation           UInt64,
    path                 String,
    page_time_sum        Float64,
    page_time_measured   UInt64,
    scroll_sum           Float64,
    scroll_measured      UInt64,
    entry_bounce_visits  UInt64
)
ENGINE = ReplacingMergeTree(generation)
PARTITION BY toYYYYMM(day)
ORDER BY (site_id, day, generation, path);

CREATE TABLE IF NOT EXISTS ds_page_settling
(
    site_id              UUID,
    day                  Date,
    generation           UInt64,
    path                 String,
    page_time_sum        Float64,
    page_time_measured   UInt64,
    scroll_sum           Float64,
    scroll_measured      UInt64,
    entry_bounce_visits  UInt64,
    built_at_part        DateTime64(6, 'UTC')
)
ENGINE = ReplacingMergeTree(generation)
PARTITION BY toStartOfHour(built_at_part)
ORDER BY (site_id, day, generation, path);

-- ds_campaign: the 5-tuple (utm_source, utm_medium, utm_campaign, utm_term, utm_content), §2.2
-- row 6. Real tuple cardinality is unmeasured (design §2.2's own caveat) — ORDER BY keeps every
-- component so a day's state prunes on any prefix the read side filters by.
CREATE TABLE IF NOT EXISTS ds_campaign
(
    site_id                   UUID,
    day                       Date,
    generation                UInt64,
    utm_source                String,
    utm_medium                String,
    utm_campaign               String,
    utm_term                  String,
    utm_content                String,
    pageviews                 UInt64,
    visits                    UInt64,
    bounce_visits             UInt64,
    duration_sum              Float64,
    duration_measured_visits  UInt64,
    visitors                  AggregateFunction(uniqExact, String)
)
ENGINE = ReplacingMergeTree(generation)
PARTITION BY toYYYYMM(day)
ORDER BY (site_id, day, generation, utm_source, utm_medium, utm_campaign, utm_term, utm_content);

CREATE TABLE IF NOT EXISTS ds_campaign_settling
(
    site_id                   UUID,
    day                       Date,
    generation                UInt64,
    utm_source                String,
    utm_medium                String,
    utm_campaign               String,
    utm_term                  String,
    utm_content                String,
    pageviews                 UInt64,
    visits                    UInt64,
    bounce_visits             UInt64,
    duration_sum              Float64,
    duration_measured_visits  UInt64,
    visitors                  AggregateFunction(uniqExact, String),
    built_at_part             DateTime64(6, 'UTC')
)
ENGINE = ReplacingMergeTree(generation)
PARTITION BY toStartOfHour(built_at_part)
ORDER BY (site_id, day, generation, utm_source, utm_medium, utm_campaign, utm_term, utm_content);

-- ds_goal: session-grain event counts (§2.2 row 7) — `count` is additive, `visitors` is the
-- exact mergeable set keyed the same way the live engine's g_out keys it (coalesce(min(visitor_id),
-- session_id), one set per event_name).
CREATE TABLE IF NOT EXISTS ds_goal
(
    site_id      UUID,
    day          Date,
    generation   UInt64,
    event_name   String,
    count        UInt64,
    visitors     AggregateFunction(uniqExact, String)
)
ENGINE = ReplacingMergeTree(generation)
PARTITION BY toYYYYMM(day)
ORDER BY (site_id, day, generation, event_name);

CREATE TABLE IF NOT EXISTS ds_goal_settling
(
    site_id      UUID,
    day          Date,
    generation   UInt64,
    event_name   String,
    count        UInt64,
    visitors     AggregateFunction(uniqExact, String),
    built_at_part DateTime64(6, 'UTC')
)
ENGINE = ReplacingMergeTree(generation)
PARTITION BY toStartOfHour(built_at_part)
ORDER BY (site_id, day, generation, event_name);

-- ds_visit: the Visitors surface's per-visit rows for one CLOSED site-local day, the ClickHouse
-- twin of Postgres visit_rollup (migration 208) and filled by the SAME SELECT the visits rollup
-- writer reads (database.VisitRollupDaySelectCH): one row per (session, visit) over every visible
-- event, vkey keyed per visit, entry/exit/referrer from the visit's first/last pageview (NULL when
-- it has none, as visit_rollup holds them), the nine dimensions from its latest event. Written only
-- for a day already closed when its build ran (built_at at or after the day's end): the open day is
-- read raw by the Visitors surface, and rewriting a whole day's visits on every open-day rebuild
-- (every ~33 s for a viewed site) would buy nothing. vkey follows the (site, day, generation)
-- prefix in the sorting key so a one-visitor read (profile, visits) touches one granule a day.
-- vkey and session_id are 32 random hex characters, the bulk of a row: ZSTD stores them in about
-- half the bytes LZ4 does (measured on a 200 k-row day of this shape on 25.8.33.6: 105 to 78 bytes
-- a row). an internal note
CREATE TABLE IF NOT EXISTS ds_visit
(
    site_id              UUID,
    day                  Date,
    generation           UInt64,
    vkey                 String CODEC(ZSTD(1)),
    vmonth               String,
    session_id           String CODEC(ZSTD(1)),
    visit_no             UInt32,
    started_at           DateTime64(6, 'UTC'),
    ended_at             DateTime64(6, 'UTC'),
    pageviews            UInt32,
    events               UInt32,
    duration             Nullable(Float64),
    has_duration_signal  Bool,
    entry_path           Nullable(String),
    exit_path            Nullable(String),
    referrer             Nullable(String),
    country              Nullable(String),
    region               Nullable(String),
    city                 Nullable(String),
    device_type          String,
    browser              Nullable(String),
    os                   Nullable(String),
    language             Nullable(String),
    screen_resolution    Nullable(String),
    timezone             Nullable(String)
)
ENGINE = ReplacingMergeTree(generation)
PARTITION BY toYYYYMM(day)
ORDER BY (site_id, day, generation, vkey, session_id, visit_no);

CREATE TABLE IF NOT EXISTS ds_visit_settling
(
    site_id              UUID,
    day                  Date,
    generation           UInt64,
    vkey                 String CODEC(ZSTD(1)),
    vmonth               String,
    session_id           String CODEC(ZSTD(1)),
    visit_no             UInt32,
    started_at           DateTime64(6, 'UTC'),
    ended_at             DateTime64(6, 'UTC'),
    pageviews            UInt32,
    events               UInt32,
    duration             Nullable(Float64),
    has_duration_signal  Bool,
    entry_path           Nullable(String),
    exit_path            Nullable(String),
    referrer             Nullable(String),
    country              Nullable(String),
    region               Nullable(String),
    city                 Nullable(String),
    device_type          String,
    browser              Nullable(String),
    os                   Nullable(String),
    language             Nullable(String),
    screen_resolution    Nullable(String),
    timezone             Nullable(String),
    built_at_part        DateTime64(6, 'UTC')
)
ENGINE = ReplacingMergeTree(generation)
PARTITION BY toStartOfHour(built_at_part)
ORDER BY (site_id, day, generation, vkey, session_id, visit_no);

-- ds_visitor_set: one row per (site, closed day, generation) holding the exact set of that day's
-- identities, (vkey, vmonth), as a mergeable uniqExact state — the Visitors pager total over N days
-- is uniqExactMerge over N rows plus the raw part of the range, instead of a GROUP BY over every
-- visit (the role visitor_month_presence's day bitmask plays in Postgres, migration 214). Built from
-- the ds_visit rows of the SAME generation, so the two cannot disagree. vmonth is a plain String on
-- both tables so the state type equals uniqExactState(vkey, vmonth) over raw events.
CREATE TABLE IF NOT EXISTS ds_visitor_set
(
    site_id      UUID,
    day          Date,
    generation   UInt64,
    identities   AggregateFunction(uniqExact, String, String)
)
ENGINE = ReplacingMergeTree(generation)
PARTITION BY toYYYYMM(day)
ORDER BY (site_id, day, generation);

CREATE TABLE IF NOT EXISTS ds_visitor_set_settling
(
    site_id      UUID,
    day          Date,
    generation   UInt64,
    identities   AggregateFunction(uniqExact, String, String),
    built_at_part DateTime64(6, 'UTC')
)
ENGINE = ReplacingMergeTree(generation)
PARTITION BY toStartOfHour(built_at_part)
ORDER BY (site_id, day, generation);

-- ds_dirty: pulse-cdc's per-flush markers (§4.2), exactly as the design specifies — 15-minute UTC
-- buckets, so every current IANA offset (all multiples of 15 minutes) places each bucket inside
-- exactly one site-local day for any timezone, and the CDC writer needs no per-site timezone at
-- all. Read with max(lsn) per (site_id, bucket); a day is dirty above a built_lsn iff some bucket
-- inside it has a marker whose lsn exceeds that built_lsn. Owned here (not internal/cdc/schema.sql)
-- because it is daystate's own invalidation signal, applied the same idempotent way.
CREATE TABLE IF NOT EXISTS ds_dirty
(
    site_id  UUID,
    bucket   DateTime('UTC'),
    lsn      UInt64
)
ENGINE = ReplacingMergeTree(lsn)
ORDER BY (site_id, bucket);
