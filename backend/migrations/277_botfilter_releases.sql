-- 277_botfilter_releases.sql: sessions an operator gave back from the bot filter (Cerberus v2, design
-- an internal note §7, phase 4b: the Warden page's one action).
--
-- The end-of-visit loop recomputes its holds from the stored facts on every pass, so a hold that is only
-- tombstoned comes back five minutes later. A release is therefore REMEMBERED here: the loop never holds a
-- session in this table and takes off any bot filter hold it finds on one, on every pass
-- (internal/botfiltersettle). The release itself tombstones the session's hold in ClickHouse at once.
--
-- No customer data: two identifiers, who released them and why, kept with the site and removed with it.
--
-- LOCK: the new table takes a brief SHARE ROW EXCLUSIVE lock on sites for its foreign key, bounded below.
--
-- OWNER: the migrating role (pulse_owner in production); the runtime credential gets its privileges from
-- pulse_owner's default privileges on public tables. No grant of its own.
--
-- ROLLBACK: rollback/277_rollback_botfilter_releases.sql (the binary reverted first).

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS botfilter_releases (
	site_id     UUID        NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
	session_id  TEXT        NOT NULL,
	released_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	-- The Warden operator (X-Operator-Id), never a customer.
	operator_id TEXT        NOT NULL,
	-- The operator's reason, as the audit row carries it.
	reason      TEXT        NOT NULL CHECK (length(reason) BETWEEN 1 AND 500),
	PRIMARY KEY (site_id, session_id)
);
