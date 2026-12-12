-- Rollback 121: remove the learned-verdict expiry.
--
-- NOTE: without expires_at a learned quarantine becomes permanent again. It also cannot demote
-- itself, because the ingest path stops calling TrackEvent for a quarantined domain, so its
-- total_events never reaches the 50-event demote bar. Rolling this back restores a rule whose
-- verdicts have no route out.
--
-- The l.threads.com release is NOT reverted. It was a measured false positive on a legitimate
-- social referrer, and re-blocking it on a schema rollback would be a data change disguised as a
-- structural one. Re-apply it by hand if that is genuinely wanted.

DROP INDEX IF EXISTS idx_reputation_expires_at;
ALTER TABLE domain_reputation DROP COLUMN IF EXISTS expires_at;
ALTER TABLE domain_reputation DROP COLUMN IF EXISTS promoted_at;
