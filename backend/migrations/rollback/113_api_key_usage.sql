-- Rollback for 113_api_key_usage.sql
--
-- DESTRUCTIVE. This table is the only record of which key read what. Dropping it
-- means a subsequent key leak cannot be scoped — under GDPR Art. 33 that is a
-- breach we would be unable to characterise. Export it before running this if any
-- key has ever authenticated a request.
--
-- api_keys is unaffected; keys keep working with no usage trail.

DROP TABLE IF EXISTS api_key_usage;
