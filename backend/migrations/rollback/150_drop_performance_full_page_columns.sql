-- Rollback for 150_drop_performance_full_page_columns.sql
-- Re-adds the columns nullable; the next performance check (pre-149 code)
-- or nothing at all (current code) writes them. Derived imagery only.

ALTER TABLE performance_checks
	ADD COLUMN IF NOT EXISTS full_page_screenshot TEXT,
	ADD COLUMN IF NOT EXISTS full_page_width INTEGER,
	ADD COLUMN IF NOT EXISTS full_page_height INTEGER;
