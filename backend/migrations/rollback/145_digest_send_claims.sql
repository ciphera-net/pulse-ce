-- Rollback for 145 — drops the digest claim table.
--
-- ⚠️ Read this before running it. Dropping the table does not restore a
-- previous behaviour; it removes the ONLY per-(user, period) record of which
-- digests have been emailed. The code that reads it must be rolled back
-- first, or every claim call fails and no digest is sent at all.
--
-- Rolling back in the correct order (code first, then this) returns the
-- system to the pre-145 state, in which the per-receipt
-- notification_deliveries read is once again the only thing standing between
-- two replicas and two emails.
--
-- There is nothing to preserve: the rows are operational bookkeeping for a
-- window that has already closed. The audit trail of what was actually
-- delivered lives in notification_deliveries, which this does not touch.

DROP INDEX IF EXISTS idx_notification_digest_sends_claimed_at;
DROP TABLE IF EXISTS notification_digest_sends;
