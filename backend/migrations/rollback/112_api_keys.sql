-- Rollback for 112_api_keys.sql
--
-- DESTRUCTIVE. Dropping api_keys invalidates every credential customers have
-- issued, and CASCADE takes the api_key_usage trail with it — which is the one
-- record that could answer "was this key used, and for what" after a leak.
-- Roll back 113 first if the trail is worth keeping.
--
-- Only safe before any key has been issued. After that, revoke keys through the
-- application (revoked_at) rather than dropping the table.

DROP TABLE IF EXISTS api_keys CASCADE;
