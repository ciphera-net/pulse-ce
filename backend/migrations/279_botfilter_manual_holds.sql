-- 279_botfilter_manual_holds.sql: visits an operator held by hand (Cerberus v2, cmd/botfilter-settle -hold; design
-- an internal note §7, step 3: the manual hold that replaces
-- cmd/cerberus-convict-sessions-ch before the previous filter is deleted).
--
-- The hold itself is a row of pulse.conviction_holds under botfilter.ManualVerdictID(), which no rule computes, so
-- the end-of-visit loop never writes or releases it. This table is its record: who held which visit and why. A
-- release on the Warden page takes the hold off and records itself in botfilter_releases; this row stays, as the
-- history of the hold.
--
-- No customer data: two identifiers, the operator and the note, kept with the site and removed with it.
--
-- LOCK: the new table takes a brief SHARE ROW EXCLUSIVE lock on sites for its foreign key, bounded below.
--
-- OWNER: the migrating role (pulse_owner in production); the runtime credential gets its privileges from
-- pulse_owner's default privileges on public tables. No grant of its own.
--
-- ROLLBACK: rollback/279_rollback_botfilter_manual_holds.sql (the binary reverted first).

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS botfilter_manual_holds (
	site_id     UUID        NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
	session_id  TEXT        NOT NULL,
	held_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
	-- The Warden operator id of whoever ran the tool, never a customer.
	operator_id TEXT        NOT NULL,
	note        TEXT        NOT NULL CHECK (length(note) BETWEEN 1 AND 500),
	PRIMARY KEY (site_id, session_id)
);
