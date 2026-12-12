-- 179_applications_kind.sql — the Startups programme shares the Open Source
-- programme's intake.
--
-- One table, two front doors. /open-source and /startups post to the same
-- handler, land in the same table and are reviewed in the same Warden queue;
-- `kind` is what tells them apart, and it decides which grant-only plan id an
-- approval leads to ('opensource' or 'startups' — see internal/plans/plans.go).
-- A second table would have meant a second admin endpoint, a second Warden page
-- and a second claim flow for a row shape that is identical.
--
-- DEFAULT 'opensource' so every existing row keeps its meaning without a
-- backfill, and NOT NULL so a future writer cannot land an application that
-- belongs to neither programme. The CHECK is the same shape as `status`: the
-- handler validates first and answers 400 naming the field; this is the guard
-- that survives a caller which never runs the handler.
--
-- ROLLBACK: rollback/179_applications_kind.sql drops the column. Startup
-- applications submitted before the rollback become indistinguishable from
-- open-source ones, so run it only while the column is still all-default.

SET lock_timeout = '5s';

ALTER TABLE opensource_applications
	ADD COLUMN IF NOT EXISTS kind TEXT NOT NULL DEFAULT 'opensource'
	CHECK (kind IN ('opensource', 'startups'));

COMMENT ON COLUMN opensource_applications.kind IS
	'Which programme the application is for: opensource (/open-source) or startups (/startups). Decides the plan id an approval grants.';
