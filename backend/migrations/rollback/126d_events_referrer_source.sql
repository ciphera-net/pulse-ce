-- Rollback 126d: drop events.referrer_source.
--
-- Safe in the sense that nothing reads it yet, and irreversible in the sense that the values are
-- gone. For asn_class that is permanent for the covered period, because the IP it was derived from
-- was discarded at the moment of the request and exists nowhere: dropping it does not merely
-- remove a column, it destroys the only record of a fact that can never be recomputed.
--
-- Prefer switching the derivation off (cerberus.SignalsEnabled = false) to dropping the column.
-- That stops new values and keeps the ones already collected.

SET lock_timeout = '5s';
ALTER TABLE events DROP COLUMN IF EXISTS referrer_source;
