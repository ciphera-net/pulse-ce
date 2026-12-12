-- Rollback 197: drop data_imports.kind.
--
-- ⚠️ Safe only while no upload import exists (SELECT count(*) FROM data_imports WHERE kind IN
-- ('upload_aggregate', 'upload_raw') = 0). Without the column the worker's queries no longer tell a
-- browser-pushed import from a pulled one: it would pick a running upload as its organization's head,
-- starving the organization's other imports, and try to step it. Cancel every upload through the
-- product (or roll back the code that creates them) first.

SET lock_timeout = '5s';

ALTER TABLE data_imports DROP CONSTRAINT IF EXISTS data_imports_kind_known;
ALTER TABLE data_imports DROP COLUMN IF EXISTS kind;
