-- Rollback for 219_cerberus_scope_added_at_index.sql (PULSE-227).
--
-- Drops the partial index over open cerberus_verdict_scope rows. GetReconcilableMarkedSessions
-- still works without it, at the full unbounded-scan cost this migration's header measures —
-- and the companion code bound in quarantine.go (markedAppealOpenSQL) stops being sargable,
-- so the 8s deadline the mark-path appeal runs under is at risk again as the backlog regrows.
-- On production prefer `DROP INDEX CONCURRENTLY IF EXISTS idx_cerberus_scope_added;` from psql
-- (outside a transaction); the plain form below takes a SHARE lock for the (short) drop.

DROP INDEX IF EXISTS idx_cerberus_scope_added;
