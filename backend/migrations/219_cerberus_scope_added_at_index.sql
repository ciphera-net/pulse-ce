-- 219_cerberus_scope_added_at_index.sql — PULSE-227 (pulse-backend#937): the index the
-- mark-path appeal needs and does not have.
--
-- ROOT CAUSE, measured on production (an internal note
-- report.md): GetReconcilableMarkedSessions (internal/database/quarantine.go) re-scans EVERY open
-- mark since the mark path began (cerberus_verdict_scope.rebutted_at IS NULL, no bound on
-- added_at at all) every 5 minutes, on the primary, under an 8s deadline. cerberus_verdict_scope
-- carries only idx_cerberus_scope_session (site_id, session_id) WHERE rebutted_at IS NULL
-- (migration 123) — nothing indexes `added_at`, so the appeal window's own time check
-- (markedAppealOpenSQL) is a plain Seq Scan + per-row filter over the whole backlog: 10,976 rows
-- total, 7,424 open, 61% already past the 24h appeal window, growing unpruned since 10-08-2026.
-- The sweep has been timing out ~6x/hour since 15:00 UTC 02-10-2026, and RebutMarkedSessions —
-- the only thing that gives a rebutted session back — has not run since.
--
-- THE FIX: a partial index holding only OPEN scope rows, shaped like idx_quarantine_live
-- (migration 122) — (site_id, added_at) WHERE <liveness predicate> — so the companion code
-- change (quarantine.go, markedAppealOpenSQL) can bound the base scan to
-- `added_at > NOW() - (window + 26 hours)` as a sargable range instead of a per-row filter over
-- the full history. idx_cerberus_scope_session stays: it serves lookups by (site_id,
-- session_id), an orthogonal access path this index does not replace.
--
-- SIZE. cerberus_verdict_scope is NOT partitioned and, measured 02-10-2026, holds 10,976 rows
-- total (7,424 matching `rebutted_at IS NULL`) — a table this small (well under 1 MB of heap) has
-- no large-table lock-safety concern of the kind migrations 216/218 guard against, so this is a
-- plain `CREATE INDEX IF NOT EXISTS` in its own transaction, same shape as migration 210
-- (idx_visit_rollup_site_date_vkey) and migration 122 (idx_quarantine_live itself) — not the
-- DO-block large-table guard those two other migrations needed.
--
-- LOCK LEVEL. A plain CREATE INDEX takes a SHARE lock on cerberus_verdict_scope for the build:
-- reads keep working, writers (ApplyVerdictScope, releaseMarkedScope/RebutMarkedSessions,
-- ClearConviction) wait for it. At this row count the build is sub-second.
--
-- ROLLBACK. rollback/219_rollback_cerberus_scope_added_at_index.sql drops the index. The sweep
-- still works without it, at the full-scan cost this migration's header measures.

-- SET LOCAL, not SET: cmd/migrate runs every file on ONE pinned connection, and a plain SET
-- outlives this file's COMMIT into every later file of the same run (see migration 218's note).
SET LOCAL lock_timeout = '5s';

CREATE INDEX IF NOT EXISTS idx_cerberus_scope_added
    ON cerberus_verdict_scope (site_id, added_at)
    WHERE rebutted_at IS NULL;
