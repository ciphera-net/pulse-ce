-- Rollback of 284_applications_kind_nonprofit.sql. Only with the binary reverted first: the handler would otherwise
-- keep accepting kind 'nonprofit' and every insert would fail the narrower CHECK.
--
-- ⚠️ The ADD CONSTRAINT below FAILS while any row has kind 'nonprofit' (that is the guard: nothing is rewritten and the
-- constraint stays dropped only until the transaction ends). Decide what becomes of those rows first; this file never
-- deletes or relabels an application.
SET lock_timeout = '5s';
ALTER TABLE opensource_applications DROP CONSTRAINT IF EXISTS opensource_applications_kind_check;
ALTER TABLE opensource_applications
	ADD CONSTRAINT opensource_applications_kind_check
	CHECK (kind IN ('opensource', 'startups'));
COMMENT ON COLUMN opensource_applications.kind IS
	'Which programme the application is for: opensource (/open-source) or startups (/startups). Decides the plan id an approval grants.';
