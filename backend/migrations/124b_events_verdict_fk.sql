-- Storage inversion, part 2 of 2: make the mark releasable.
--
-- The foreign key is what turns `cerberus_verdict_id` from an integer nobody can interpret into a
-- handle on the verdict that put it there. Revoking one verdict releases everything it took, by
-- id, in one statement — which is the property that makes a five-month backfill sweep a safe thing
-- to run, and its absence is why v1's enforcement window had to be kept narrow instead.
--
-- ON DELETE is deliberately left as NO ACTION. A verdict is never deleted — it is revoked, which
-- is recorded, or it expires, which is recorded. If someone tries to DELETE one while events still
-- reference it, the database refuses, and that refusal is correct: the alternative (CASCADE) would
-- delete the customer's events, and SET NULL would silently un-convict them with nothing in the
-- ledger to say so.
--
-- A separate file from 124a for the lock reason given there. This one also builds an index, so it
-- is the more expensive half — cheap now at 45,395 rows and only ever more expensive.
--
-- The partial index carries the FK's own weight: without an index on the referencing column, every
-- attempt to revoke or expire a verdict makes Postgres scan `events` to check for referencing
-- rows. Partial because the column is NULL on essentially every row, so the index holds only the
-- convictions.

SET lock_timeout = '5s';

CREATE INDEX IF NOT EXISTS idx_events_cerberus_verdict
    ON events (cerberus_verdict_id)
    WHERE cerberus_verdict_id IS NOT NULL;

ALTER TABLE events
    DROP CONSTRAINT IF EXISTS events_cerberus_verdict_id_fkey;

ALTER TABLE events
    ADD CONSTRAINT events_cerberus_verdict_id_fkey
    FOREIGN KEY (cerberus_verdict_id) REFERENCES cerberus_verdicts(id);
