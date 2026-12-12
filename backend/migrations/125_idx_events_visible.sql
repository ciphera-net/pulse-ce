-- The visible-events index. ITS OWN FILE, ITS OWN STEP, AND IT WANTS A MAINTENANCE WINDOW.
--
-- Every other operation in this sequence is metadata-only: adding a nullable column with no
-- default does not rewrite anything, and the lock is held for microseconds. This one is different
-- — it BUILDS, so it holds ACCESS EXCLUSIVE on the parent and on all 14 partitions for as long as
-- the build takes, and ingest blocks behind it.
--
-- CREATE INDEX CONCURRENTLY is not available, and not because nobody thought of it:
-- cmd/migrate wraps every file in one transaction, and CONCURRENTLY cannot run inside one. Saying
-- so here rather than leaving the next reader to discover it and "fix" the runner.
--
-- It is cheap NOW — 45,395 rows — and it only ever gets more expensive. That is the whole argument
-- for doing it at this size rather than at the size where it starts to matter.
--
-- The predicate matches the read paths exactly, which is what makes the index usable rather than
-- merely present: every aggregate says `WHERE excluded = false AND cerberus_verdict_id IS NULL`,
-- and Postgres will only choose a partial index when it can prove the query implies the index's
-- predicate. If a future read path spells the filter differently, this index silently stops being
-- used and nothing reports it — the plan just gets slower.

SET lock_timeout = '5s';

CREATE INDEX IF NOT EXISTS idx_events_visible
    ON events (site_id, timestamp)
    WHERE excluded = false AND cerberus_verdict_id IS NULL;
