-- Rollback 201: drop imported_events.
--
-- ⚠️ Roll back the code that writes and reads it first (the upload pipeline's events stage, Matomo's
-- Events.getName step, the goals read and the purger's importedTables entry), or every one of them
-- fails on the missing table. The loss is every imported event row; an import keeps its other tables.

SET lock_timeout = '5s';

DROP TABLE IF EXISTS imported_events;
