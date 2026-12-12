-- 175_opensource_applications.sql — the Open Source programme's intake.
--
-- Contract: an internal note §4a, fixed before
-- the build fanned out. The tier itself is already in internal/plans/plans.go;
-- this table is the APPLICATION that precedes a grant, and it is deliberately
-- not part of billing. An application is correspondence; a grant is the billing
-- act. Approving one does not perform the other, and the two are recorded in
-- two places on purpose.
--
-- 🔴 organization_id IS NULLABLE, AND THAT IS THE WHOLE SHAPE OF THE FEATURE.
-- The form is ANONYMOUS on /open-source (ruling 02-09-2026; the
-- in-product form was recommended and overridden), so an applicant has no
-- account, no session and no organisation at the moment they write in. Approve
-- therefore cannot auto-grant: an operator replies, the applicant signs up or
-- names an existing workspace, and this column is filled in then. NOT NULL here
-- would have forced either a fabricated org id or the in-product form that was
-- ruled against.
--
-- NO FOREIGN KEY on organization_id, matching every other org reference in this
-- database. Pulse's `organizations` is a MIRROR of ciphera-id and production
-- does not have the table at all (migration 019 dropped it on upgrade); see the
-- note in migration 092 and the one in dbtesting/helpers.go that a stub FK here
-- once cost a CI cycle.
--
-- contact_email IS STORED PLAIN, deliberately. It is voluntary business
-- correspondence — the same class of data a support inbox holds — and it is the
-- only way to answer the person who wrote in. It is NOT visitor data, so it is
-- outside sites.data_retention_months and outside the ingest retention sweeps.
-- At programme scale (single-digit rows a month, captcha-gated and rate-limited)
-- no retention sweep is written; that is a decision with a revisit trigger, not
-- an omission — see the RETENTION note below.
--
-- LENGTHS ARE ENFORCED IN BOTH PLACES, on purpose. The handler validates first
-- and returns a 400 naming the field, which is the message a person needs;
-- these CHECKs mean a SECOND writer — a backfill, a psql session, a future admin
-- path — cannot land a row the read path and the notification email were never
-- sized for. The handler's numbers and these are the same numbers.
--
-- THE DECIDED TRIPLE MOVES TOGETHER. A decided application has a decider, an
-- instant and a terminal status, or it has none of the three. The constraint
-- says so rather than trusting separate UPDATE statements to agree forever. The
-- handler additionally refuses to decide an already-decided row (409, so a
-- double-click cannot silently flip a decision), but that is a handler rule and
-- this is the one that survives a caller which never runs it.
--
-- NO INDEX, and the reason is measured rather than assumed. The only read is
-- `WHERE status = $1 ORDER BY created_at DESC LIMIT 200` from Warden's
-- Applications page, against a table whose expected population is tens of rows.
-- A sort over that is faster than the index lookup that would replace it, and
-- migration 169 already established that this codebase wants EXPLAIN evidence
-- before an index rather than a reflex. Revisit at roughly 50k rows — which,
-- given the captcha and the expensive-tier rate limit on the public route,
-- would itself be the more interesting fact.
--
-- RETENTION. Nothing sweeps this table. That is the honest answer at programme
-- scale and it is written down here because the 28-08-2026 retention review
-- found nine tables growing forever precisely because nobody wrote the sweep
-- next to the table. The revisit trigger is the same 50k above, or the first
-- erasure request naming an applicant — whichever comes first.
--
-- ROLLBACK: rollback/175_opensource_applications.sql drops the table. What is
-- lost is the programme's own application record; the grants themselves live in
-- organization_billing and are untouched by it.

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS opensource_applications (
	id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),

	project_name    TEXT NOT NULL CHECK (project_name  <> '' AND char_length(project_name)  <=  200),
	project_url     TEXT NOT NULL CHECK (project_url   <> '' AND char_length(project_url)   <=  500),
	contact_email   TEXT NOT NULL CHECK (contact_email <> '' AND char_length(contact_email) <=  320),
	description     TEXT NOT NULL CHECK (description   <> '' AND char_length(description)   <= 4000),

	status          TEXT NOT NULL DEFAULT 'pending'
	                CHECK (status IN ('pending', 'approved', 'denied')),

	-- The Ciphera ID `sub` of the operator, relayed by Warden in X-Operator-Id
	-- and resolved BEFORE the mutation (see api.adminActor). A UUID column, so a
	-- malformed operator id is refused up front rather than failing an insert
	-- after the decision has already landed.
	decided_by      UUID,
	decided_at      TIMESTAMPTZ,
	decision_note   TEXT CHECK (decision_note IS NULL OR char_length(decision_note) <= 4000),

	-- Attached when the approved project's workspace becomes known, which is
	-- AFTER the decision, not with it. NULL is the normal state of a live row.
	organization_id UUID,

	created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),

	CONSTRAINT opensource_applications_decision_is_whole CHECK (
		(status =  'pending' AND decided_by IS     NULL AND decided_at IS     NULL) OR
		(status <> 'pending' AND decided_by IS NOT NULL AND decided_at IS NOT NULL)
	)
);

COMMENT ON TABLE opensource_applications IS
	'Applications to the Open Source plan programme, submitted anonymously from /open-source. An application is correspondence, not a billing object: approving one records the programme decision, while the grant remains a separate act on the organisation.';

COMMENT ON COLUMN opensource_applications.organization_id IS
	'NULL until the approved project names a workspace. Anonymous applicants have no organisation at submission time, so approve never auto-grants.';

COMMENT ON COLUMN opensource_applications.contact_email IS
	'Voluntary business correspondence, stored plain — the only way to answer the applicant. Not visitor data; outside sites.data_retention_months.';
