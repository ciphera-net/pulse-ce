-- rollback/229_rollback_imported_mirror_version.sql — reverts 229_imported_mirror_version.sql.
-- Run only with the binary reverted: database.visibleImport reads data_imports.mirror_version, and
-- every import scope fails without it. The ClickHouse copy (pulse_imported.*) is left as it is; with
-- CH_IMPORT_MIRROR and CH_READ_IMPORTED off nothing reads or writes it, and dropping the six tables
-- there is safe at any time (the reconciler recreates them and re-copies).

SET lock_timeout = '5s';

DROP TRIGGER IF EXISTS imported_daily_mirror_ins ON imported_daily;
DROP TRIGGER IF EXISTS imported_daily_mirror_upd ON imported_daily;
DROP TRIGGER IF EXISTS imported_daily_mirror_del ON imported_daily;
DROP TRIGGER IF EXISTS imported_monthly_mirror_ins ON imported_monthly;
DROP TRIGGER IF EXISTS imported_monthly_mirror_upd ON imported_monthly;
DROP TRIGGER IF EXISTS imported_monthly_mirror_del ON imported_monthly;
DROP TRIGGER IF EXISTS imported_acquisition_mirror_ins ON imported_acquisition;
DROP TRIGGER IF EXISTS imported_acquisition_mirror_upd ON imported_acquisition;
DROP TRIGGER IF EXISTS imported_acquisition_mirror_del ON imported_acquisition;
DROP TRIGGER IF EXISTS imported_dimensions_mirror_ins ON imported_dimensions;
DROP TRIGGER IF EXISTS imported_dimensions_mirror_upd ON imported_dimensions;
DROP TRIGGER IF EXISTS imported_dimensions_mirror_del ON imported_dimensions;
DROP TRIGGER IF EXISTS imported_events_mirror_ins ON imported_events;
DROP TRIGGER IF EXISTS imported_events_mirror_upd ON imported_events;
DROP TRIGGER IF EXISTS imported_events_mirror_del ON imported_events;
DROP FUNCTION IF EXISTS imported_mirror_bump_dated();
DROP FUNCTION IF EXISTS imported_mirror_bump_monthly();
ALTER TABLE data_imports DROP COLUMN IF EXISTS mirror_version;
