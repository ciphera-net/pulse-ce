-- Rollback of 314_uptime_domain_expiry.sql: drops the registry's facts and the expiry check's constraint. Roll back the
-- code that reads and writes them first (the registry read, the domain route), or its statements will error. Expiry
-- checks lose what they are: delete them first (DELETE FROM uptime_monitors WHERE kind = 'expiry').

SET LOCAL lock_timeout = '5s';

ALTER TABLE uptime_monitors DROP CONSTRAINT IF EXISTS uptime_monitors_expiry_check;
DROP TABLE IF EXISTS uptime_domain_facts;
