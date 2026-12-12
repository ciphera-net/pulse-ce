-- Rollback for 139 — remove the provenance/failure/multi-run columns.
--
-- ⚠️ IF MIGRATION 140 IS APPLIED, ROLL THAT BACK FIRST. 140 renames this table
-- and leaves `pagespeed_checks` as a compatibility VIEW, and the statements below
-- are `ALTER TABLE ... DROP COLUMN`, which Postgres refuses on a view. Run
-- rollback/140_performance_rename.sql, then this one.
--
-- This DISCARDS data that cannot be reconstructed: the Lighthouse version each
-- check ran under, the per-run spread behind each median, and every error row's
-- cause. Error rows themselves survive the rollback as rows with NULL scores and
-- no way to tell they were failures — so if any have been written, delete them
-- deliberately rather than leaving score-less ok-looking rows behind:
--
--   DELETE FROM pagespeed_checks WHERE status = 'error';   -- run BEFORE this file
--
-- Dropping the columns drops their constraints with them; the explicit
-- DROP CONSTRAINTs below are for the case where a partial forward run left the
-- constraints without the columns having been removed.

SET lock_timeout = '5s';

ALTER TABLE pagespeed_checks
    DROP CONSTRAINT IF EXISTS pagespeed_checks_status_check,
    DROP CONSTRAINT IF EXISTS pagespeed_checks_source_check,
    DROP CONSTRAINT IF EXISTS pagespeed_checks_error_message_check,
    DROP CONSTRAINT IF EXISTS pagespeed_checks_error_has_no_data_check,
    DROP CONSTRAINT IF EXISTS pagespeed_checks_runs_check,
    DROP CONSTRAINT IF EXISTS pagespeed_checks_runs_detail_check;

ALTER TABLE pagespeed_checks
    DROP COLUMN IF EXISTS lighthouse_version,
    DROP COLUMN IF EXISTS source,
    DROP COLUMN IF EXISTS runs,
    DROP COLUMN IF EXISTS runs_detail,
    DROP COLUMN IF EXISTS status,
    DROP COLUMN IF EXISTS error;

DELETE FROM schema_migrations WHERE filename = '139_pagespeed_provenance.sql';
