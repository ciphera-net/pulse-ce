-- Rollback for 134 — remove the Bing Webmaster integration.
--
-- ⚠️ ROLL THE APPLICATION BACK FIRST. The syncer is registered in cmd/server/main.go and will
-- error on every tick against a missing table, and the connect card will 500 rather than degrade.
--
-- ⚠️ THIS DESTROYS SYNCED HISTORY AND THE STORED CREDENTIAL. bing_daily is re-fetchable from Bing
-- on reconnect, so that loss is recoverable. The encrypted API key is NOT: it exists only here, and
-- every affected user has to paste theirs again from Bing Webmaster Tools > Settings > API Access.
-- If the intent is to pause syncing rather than remove the integration, set
-- `status = 'error'` on the connections instead of running this.

DROP TABLE IF EXISTS bing_daily;
DROP TABLE IF EXISTS bing_connections;
