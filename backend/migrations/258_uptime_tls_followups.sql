-- 258_uptime_tls_followups.sql — the certificate's two next steps (iris migration 049, copy round 8; plan
-- an internal note): an email three days before NotAfter and one on the
-- day a check fails on the expired certificate. Each records the NotAfter it was sent for, as tls_expiry_notified_for
-- (135) does for the 14-day email: sent once per certificate, re-armed by a renewal (a new NotAfter), with no
-- notification-state table and no reset job.
--
-- LOCK: two nullable columns with no default: ADD COLUMN takes ACCESS EXCLUSIVE on uptime_monitors for a catalog
-- change only (no rewrite).
--
-- ROLLBACK: rollback/258_rollback_uptime_tls_followups.sql (the binary reverted first).

SET lock_timeout = '5s';

ALTER TABLE uptime_monitors ADD COLUMN IF NOT EXISTS tls_expiry_soon_notified_for TIMESTAMPTZ;
ALTER TABLE uptime_monitors ADD COLUMN IF NOT EXISTS tls_expired_notified_for TIMESTAMPTZ;
