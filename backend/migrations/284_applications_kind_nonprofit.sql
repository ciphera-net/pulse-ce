-- 284_applications_kind_nonprofit.sql — the Nonprofit programme shares the Open Source and Startups intake.
--
-- A third kind on opensource_applications.kind: 'nonprofit' (registered nonprofits and NGOs). Same table, same review
-- queue, same single-use claim flow; the kind decides the grant-only plan id an approval leads to (internal/plans).
--
-- 🔑 The constraint being replaced is the ANONYMOUS inline column CHECK that 179_applications_kind.sql added
-- (`ADD COLUMN ... CHECK (kind IN ('opensource', 'startups'))`). Postgres names such a constraint
-- <table>_<column>_check, so it is opensource_applications_kind_check. No other migration touches the column's
-- constraints (grep of migrations/ for opensource_applications and kind: 175 creates the table without a kind, 179 adds
-- it). DROP ... IF EXISTS then ADD under the same name keeps the name stable for the next widening.
--
-- LOCK: ALTER TABLE ... ADD CONSTRAINT takes ACCESS EXCLUSIVE and validates every row once. The table holds a few
-- hundred rows at most (one per application), so the scan is instant; lock_timeout makes a blocked statement fail
-- rather than queue behind a long transaction and stall every reader of the table.
--
-- ROLLBACK: rollback/284_rollback_applications_kind_nonprofit.sql.

SET lock_timeout = '5s';

ALTER TABLE opensource_applications DROP CONSTRAINT IF EXISTS opensource_applications_kind_check;
ALTER TABLE opensource_applications
	ADD CONSTRAINT opensource_applications_kind_check
	CHECK (kind IN ('opensource', 'startups', 'nonprofit'));

COMMENT ON COLUMN opensource_applications.kind IS
	'Which programme the application is for: opensource (/open-source), startups (/startups) or nonprofit (/nonprofits). Decides the plan id an approval grants.';
