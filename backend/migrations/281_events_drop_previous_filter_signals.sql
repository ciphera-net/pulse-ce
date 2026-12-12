-- 281_events_drop_previous_filter_signals.sql: the previous bot filter's six signal columns leave Postgres `events`
-- where the table still exists. Ingest stopped writing them (detection_score, ua_class, asn_class, referrer_source,
-- signal_rev, ja4_class; Cerberus v2 ask 9 b, an internal note, Log 28-11), and the
-- column registry (internal/database/eventcols.go) no longer names them, which TestEventColumns_CoverSchema holds
-- equal to this table.
--
-- WHERE IT ACTS: production has no Postgres `events` since 12-10-2026 (events live in ClickHouse pulse.events, whose
-- columns are dropped by hand, separately), so there this is a no-op. Staging's database and CI's still carry the
-- table. quarantined_events keeps its copies until the table itself goes (PUL-100).
--
-- LOCK: DROP COLUMN on the partitioned parent is a catalog change (no rewrite) under ACCESS EXCLUSIVE, bounded below.
--
-- ROLLBACK: rollback/281_rollback_events_drop_previous_filter_signals.sql (the binary reverted first). It restores the
-- columns empty: what they held is not recoverable from anywhere, and nothing read it.

SET LOCAL lock_timeout = '5s';

ALTER TABLE IF EXISTS events
	DROP COLUMN IF EXISTS detection_score,
	DROP COLUMN IF EXISTS ua_class,
	DROP COLUMN IF EXISTS asn_class,
	DROP COLUMN IF EXISTS referrer_source,
	DROP COLUMN IF EXISTS signal_rev,
	DROP COLUMN IF EXISTS ja4_class;
