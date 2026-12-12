-- pulse.page_daily (PUL-17 Phase 2): the per-page daily rollup on ClickHouse, written by
-- pulse-backend's legacy aggregator beside the Postgres table (migration 186) and read by the
-- Pages tab's trend and the page-decay watcher. Applied idempotently by chwriter.ApplySchema on
-- the writer's first use: CREATE ... IF NOT EXISTS, safe to re-run, the convention
-- internal/cdc/schema.sql and internal/analytics/daystate/schema.sql already follow.
--
-- Design: an internal note
--
-- Columns mirror the Postgres table's (site_id, date, path, pageviews, visitors); `date` is the
-- SITE's local calendar day, exactly as there. created_at/updated_at are not carried: nothing
-- reads them, and `version` is what orders writes here.
--
-- ReplacingMergeTree(version, deleted), ORDER BY (site_id, date, path): one logical row per
-- (site, day, path), its newest `version` winning, `deleted = 1` hiding the key (a path that left
-- a recomputed day, or a site's analytics reset). Readers use FINAL and `deleted = 0`. `version`
-- is microseconds on the Postgres clock: the writer's read start for a dual write, the row's
-- updated_at for cmd/sync-page-daily-ch's copy, the reset's own clock for a reset.
--
-- 🔴 NO TTL AND NO RETENTION PURGE, ON PURPOSE. The table exists because a page's history must
-- outlive raw events (migration 186's header); the daystate builder's retention pass deletes
-- pulse.events and ds_* rows per site and must never reach this table (it names its tables
-- explicitly; this one is not among them).
--
-- PARTITION BY month of `date`: every version of a key lands in one partition, so FINAL can skip
-- merging across partitions (do_not_merge_across_partitions_select_final).
CREATE TABLE IF NOT EXISTS pulse.page_daily
(
    site_id    UUID,
    date       Date,
    path       String,
    pageviews  UInt64,
    visitors   UInt64,
    version    UInt64,
    deleted    UInt8
)
ENGINE = ReplacingMergeTree(version, deleted)
PARTITION BY toYYYYMM(date)
ORDER BY (site_id, date, path);
