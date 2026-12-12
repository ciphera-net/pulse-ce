-- Rollback 198: drop data_imports.started_by_user_id.
--
-- ⚠️ Roll back the code that reads it first (M13's producer and the create paths), or every read of
-- a data_imports row fails on the missing column. The loss is who started each import.

SET lock_timeout = '5s';

ALTER TABLE data_imports DROP COLUMN IF EXISTS started_by_user_id;
