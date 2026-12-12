-- Rollback of 258_uptime_tls_followups.sql. Only with the binary reverted first: the uptime checker reads and writes
-- both columns. A certificate already inside its three days, or expired, would then get no further step.
SET lock_timeout = '5s';
ALTER TABLE uptime_monitors DROP COLUMN IF EXISTS tls_expired_notified_for;
ALTER TABLE uptime_monitors DROP COLUMN IF EXISTS tls_expiry_soon_notified_for;
