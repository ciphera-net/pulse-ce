-- 150_drop_performance_full_page_columns.sql
--
-- The contract half of the site_captures expand-contract (149 was the
-- expand; the code stopped reading these 19-08 and stopped WRITING them in
-- the same day's contract-prep commit — this drop ships only after that
-- code is deployed, so no live writer can race the migration).
--
-- WHY. The full-page capture's home is site_captures; these columns were
-- its one-day interim home (migration 148, the D6h2 ship) and holding blobs
-- in two places is how write-only columns and stale reads are born.
--
-- ROLLBACK. rollback/150_drop_performance_full_page_columns.sql re-adds the
-- columns nullable — the data they held is derived imagery the capture
-- sweep recreates; nothing is lost that a sweep tick does not restore.
-- ⚠️ A rollback of the BACKEND to a pre-149 image additionally requires
-- this rollback file first (that code INSERTs into these columns).

ALTER TABLE performance_checks
	DROP COLUMN IF EXISTS full_page_screenshot,
	DROP COLUMN IF EXISTS full_page_width,
	DROP COLUMN IF EXISTS full_page_height;
