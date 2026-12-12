-- pulse.funnel_daily (PUL-17 Phase 2): the saved-funnel daily rollup on ClickHouse, written by the
-- shared rollup writer's `funnels` kind (internal/aggregator/funnels_rollup.go) beside the Postgres
-- table (migration 209), inside the same transaction and BEFORE it (ClickHouse first), and read by
-- the saved-funnel stats, list and trends for every writer-confirmed closed day. Applied
-- idempotently by chwriter on the writer's first funnel_daily use: CREATE ... IF NOT EXISTS.
--
-- Design: an internal note
--
-- Its OWN file, not a statement in schema.sql: chwriter applies each table's schema on its own, so
-- a writer user missing this table's grant fails funnel_daily writes only and never page_daily's.
--
-- Columns mirror the Postgres table's (site_id, funnel_id, date, step_no, reached, from_prev_times,
-- from_entry_times); `date` is the SITE's local calendar day, exactly as there. computed_at is not
-- carried: nothing reads it, and `version` is what orders writes here.
--
-- ReplacingMergeTree(version, deleted), ORDER BY (site_id, funnel_id, date, step_no): one logical
-- row per (site, funnel, day, step), its newest `version` winning, `deleted = 1` hiding the key (a
-- step pruned after the funnel lost steps). Readers use FINAL and `deleted = 0`. `version` only
-- ever grows per key: every writer of a (site, day) holds that day's rollup advisory lock and
-- writes at max(its read start in microseconds, the highest version the day's rows already carry
-- + 1).
--
-- No TTL: like the Postgres table (migration 209: anonymous counts and durations, retention-exempt),
-- the rows outlive raw events. A deleted funnel's or site's rows are removed by the orphan sweep,
-- a site's analytics reset by a deletion (database.FunnelDailyCHDeleteSiteSQL).
--
-- PARTITION BY month of `date`: every version of a key lands in one partition, so FINAL can skip
-- merging across partitions (do_not_merge_across_partitions_select_final).
CREATE TABLE IF NOT EXISTS pulse.funnel_daily
(
    site_id          UUID,
    funnel_id        UUID,
    date             Date,
    step_no          UInt8,
    reached          UInt64,
    from_prev_times  Array(Float64),
    from_entry_times Array(Float64),
    version          UInt64,
    deleted          UInt8
)
ENGINE = ReplacingMergeTree(version, deleted)
PARTITION BY toYYYYMM(date)
ORDER BY (site_id, funnel_id, date, step_no);
