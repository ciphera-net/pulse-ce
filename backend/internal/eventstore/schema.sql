-- internal/eventstore's own ClickHouse table (Phase 4 step 6, an internal note
-- §4A.11). No semicolon may appear in these comments: ensureSchema splits the file on them. Applied by the Store
-- before its first rewrite, as the write identity (CREATE TABLE, INSERT and SELECT on
-- exactly this table).
--
-- pagerule_rewrite_map: one rewrite window's mapping from a stored (path, raw_path, excluded) triple, keyed by an
-- injective string the server builds, to what the current page rules make of it. The rewrite's INSERT … SELECT joins
-- pulse.events FINAL to it. Measured on 11-10-2026: passing the same mapping as array parameters to transform() took
-- ~2 KB of query memory per key (143 MiB at 73 k keys) against the write identity's 100 MB cap. the join's hash table
-- over this table took 47 MiB for a whole 18 k-key window, insert included. Rows are written once per window, read
-- once, and expire after a day: nothing reads a job's mapping after the job.
CREATE TABLE IF NOT EXISTS pagerule_rewrite_map
(
    site_id    UUID,
    job        UInt64,
    window_lo  DateTime64(6, 'UTC'),
    k          String,
    path       String,
    raw_path   Nullable(String),
    excluded   Bool,
    written_at DateTime DEFAULT now()
)
ENGINE = MergeTree
ORDER BY (site_id, job, window_lo, k)
TTL written_at + INTERVAL 1 DAY;
