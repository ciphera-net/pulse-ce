-- Rollback of 288_bing_error_without_key.sql: nothing to undo. The migration removed Bing API keys from stored error
-- messages and kept no copy of them, on purpose, so the messages stay as they are.
SELECT 1;
