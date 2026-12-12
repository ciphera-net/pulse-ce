-- 319_uptime_domain_warned.sql: the domain expiry check's warning email, once per check and expiry date (the Uptime
-- module's phase 3; the email's words ruled 08-12-2026, R36 and R38; Iris type uptime_domain_expiring, its migration
-- 066).
--
-- warned_for is the expiry the warning went out for, warned_at when it went. A renewal moves expires_at past
-- warned_for, which re-arms the warning for the next expiry with no reset job, as the certificate emails' watermarks
-- do (migration 135). An answered read of another domain starts the row's watermark afresh; a read of another domain
-- the registry did not answer deletes the old row first (SaveUptimeDomainRead). The domain page says "Pulse emailed
-- you on <date>" from warned_at, only while warned_for is the expiry it shows.
SET lock_timeout = '5s';

ALTER TABLE uptime_domain_facts
    ADD COLUMN IF NOT EXISTS warned_for TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS warned_at  TIMESTAMPTZ;
