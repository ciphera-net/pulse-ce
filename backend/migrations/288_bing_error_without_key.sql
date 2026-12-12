-- 288_bing_error_without_key.sql — a stored Bing error never carries the API key.
--
-- Until this release a Bing request that got no answer (a timeout, a refused connection, a DNS or TLS failure) put the
-- whole request URL in its error, and Bing's URL carries the account's API key in its query string. The syncer stored
-- that text as the connection's error_message, which the status read serves to the site's members, while the key
-- itself is kept encrypted (encrypted_api_key). The client no longer does (internal/bing/client.go, requestFailed);
-- this removes the key from any message stored before and leaves the rest of each message as it was.
-- Record: an internal note
--
-- The key is the value after apikey= up to the next &, double quote or space (Go quotes the URL in its error). A
-- second run changes nothing: [removed] is its own replacement. One row per connected site, so the update is instant;
-- lock_timeout makes a blocked statement fail rather than queue behind a long transaction.
--
-- ROLLBACK: rollback/288_rollback_bing_error_without_key.sql (nothing to restore: the removed keys are kept nowhere).

SET LOCAL lock_timeout = '5s';

UPDATE bing_connections
   SET error_message = regexp_replace(error_message, 'apikey=[^&"[:space:]]+', 'apikey=[removed]', 'g')
 WHERE error_message LIKE '%apikey=%';
