-- Rollback 203: drop report_snapshots.
-- Destroys every frozen report; each shared link then answers 404, which is the same answer a
-- revoked link gives. Roll back 204 first: it adds a foreign key from this table.
SET lock_timeout = '5s';

DROP TABLE IF EXISTS report_snapshots;
