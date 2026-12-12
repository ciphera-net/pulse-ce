-- 198: every import records the person who started it (28-09-2026, PULSE-121 M13).
--
-- Design: an internal note §3.10c, decision M13-f.
--
-- M13 notifies the person who started an import when a pull import completes or any import stops.
-- connected_by_user_id cannot be that person: only the pull-kind connect path writes it, so for
-- every upload source (four of the six) the only record of who started the import was
-- org_audit_log.actor_id on the data_import_started row. started_by_user_id is set at create for
-- every kind (CreateDataImport and CreateUploadDataImport).
--
-- 🔑 NO FOREIGN KEY, like connected_by_user_id beside it: pulse has no users table (identity lives in
-- ciphera-id), so there is nothing to reference.
--
-- 🔴 ERASURE NULLS IT AND NEVER FAILS AN UPLOAD FOR IT. SeverDataImportConnector clears it beside
-- connected_by_user_id in the same transaction. Unlike the connector, the starter holds no
-- credential, so an import the erased person only STARTED keeps running (an upload's batches come
-- from whoever holds the file); only the connector's live import is failed with connector_erased.
-- A NULL starter means "the person is gone", and M13 then addresses the site's members who hold
-- integrations.manage instead.
--
-- NO BACKFILL. Rows created before this migration keep NULL, and M13 treats them exactly like a
-- gone starter (the integrations.manage fallback). The audit log's actor_id could name an upload's
-- starter, but it also still names people erasure already removed from data_imports, and
-- re-attaching one of them here would undo part of an erasure.
--
-- FAST: nullable, no default, a catalogue-only change. lock_timeout bounds the brief ACCESS
-- EXCLUSIVE lock. No index: the one reader that filters on it is the erasure, which already scans
-- data_imports by connected_by_user_id without one, and the table holds one row per site at most
-- live.
--
-- ROLLBACK. rollback/198_data_imports_started_by.sql drops the column. The loss is who started each
-- import; M13's producer then addresses every notification to the integrations.manage fallback.

SET lock_timeout = '5s';

ALTER TABLE data_imports ADD COLUMN IF NOT EXISTS started_by_user_id UUID;

COMMENT ON COLUMN data_imports.started_by_user_id IS
    'The ciphera-id user who started this import (M13-f), any kind. NULL = unknown (pre-198) or erased. Never a foreign key: pulse has no users table.';
