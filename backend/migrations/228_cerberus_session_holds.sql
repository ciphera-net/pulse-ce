-- 228_cerberus_session_holds.sql — Phase 3 of the one-transactional / one-analytical database
-- programme (an internal note §3): convictions as a
-- per-SESSION set, replicated to ClickHouse on the existing CDC stream.
--
-- WHAT IT IS. One row per (site_id, session_id) that has at least one row in `events` carrying a
-- cerberus_verdict_id — the mark lifted to the session. Invariant H (design §3): a hold exists
-- exactly when the session has a marked row, and first_at / last_at are the earliest and latest
-- marked timestamps. verdict_id names the verdict on the earliest marked row (attribution only).
-- It is kept by database.syncSessionHolds, called inside every transaction that changes a mark or
-- deletes a marked row, behind CERBERUS_SESSION_HOLDS (default off: no row is ever written).
--
-- WHY NOT A MIRROR OF cerberus_verdict_scope ⋈ cerberus_verdicts. Release is path dependent: a
-- released row is handed only to another verdict that is enforcing, unrevoked and unexpired AT
-- RELEASE TIME, and a mark outlives its own verdict's expiry. The ledger does not record that
-- path, so "live scope" is not today's visibility (measured 09-10-2026: 847 live-scope sessions
-- unmarked, 1 marked session with no live scope row). The holds table records the outcome instead.
--
-- REPLICA IDENTITY FULL: a DELETE then carries the whole old row (site_id, first_at, last_at), so
-- pulse-cdc writes the ClickHouse tombstone and the day-state dirty markers for the hold's range
-- without a lookup — the lookup `events` needs because it keeps the default identity (migration
-- 223's header). The table is small (~31k rows) and written ~200 times an hour, so the extra WAL
-- of a full old tuple on UPDATE/DELETE is negligible here, unlike on `events`.
--
-- THE PUBLICATION. Added to the EXISTING pulse_events_cdc publication (design §1.2): one slot, one
-- commit order, one watermark for the event-row marks and the holds that describe them. Guarded on
-- pg_publication like migration 223, because staging's database has no publication; and on
-- pg_publication_rel, because ALTER PUBLICATION ... ADD TABLE fails on a table already in it.
-- Adding the table while the old pulse-cdc still streams is safe ONLY because nothing writes a
-- hold until CERBERUS_SESSION_HOLDS=on: pgoutput sends a table's Relation message with its first
-- change, so with no change the old decoder never meets the new relation. Rollout order: this
-- migration, then the new pulse-cdc, then the flag (design §9).
--
-- No index beyond the primary key: every writer reads and writes by (site_id, session_id), the
-- backfill walks the key in order, and pulse-cdc never reads this table.
--
-- LOCK: CREATE TABLE with a foreign key takes SHARE ROW EXCLUSIVE on `sites` for the instant of
-- the create (as 214, 217 and 225 do). A RE-RUN takes no lock at all: CREATE TABLE IF NOT EXISTS
-- skips before the foreign key is processed, and the comment, identity and publication changes are
-- each guarded by a catalog check, because COMMENT ON and ALTER PUBLICATION ... ADD TABLE take
-- SHARE UPDATE EXCLUSIVE and ALTER TABLE ... REPLICA IDENTITY takes ACCESS EXCLUSIVE on the table
-- whether or not they would change anything (TestMigration228TakesNoLockWhenAlreadyApplied; the
-- unguarded COMMENT was caught by it).
--
-- ROLLBACK: rollback/228_rollback_cerberus_session_holds.sql removes the table from the
-- publication and drops it. Only with the binary reverted or CERBERUS_SESSION_HOLDS off.

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS cerberus_session_holds (
    site_id    UUID        NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    session_id TEXT        NOT NULL,
    verdict_id UUID        NOT NULL,
    first_at   TIMESTAMPTZ NOT NULL,
    last_at    TIMESTAMPTZ NOT NULL,
    held_since TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (site_id, session_id),
    CONSTRAINT cerberus_session_holds_range_ordered CHECK (first_at <= last_at)
);

-- Every change below is behind a catalog check: COMMENT ON, ALTER TABLE ... REPLICA IDENTITY and
-- ALTER PUBLICATION ... ADD TABLE each lock the table even when they would change nothing.
DO $$
BEGIN
    IF obj_description('public.cerberus_session_holds'::regclass, 'pg_class') IS NULL THEN
        COMMENT ON TABLE cerberus_session_holds IS
            'One row per convicted session: the session has at least one events row with cerberus_verdict_id set. Kept in the marking transaction by database.syncSessionHolds; replicated to ClickHouse pulse.conviction_holds by pulse-cdc.';
    END IF;

    IF (SELECT relreplident FROM pg_class WHERE oid = 'public.cerberus_session_holds'::regclass) <> 'f' THEN
        ALTER TABLE cerberus_session_holds REPLICA IDENTITY FULL;
    END IF;

    IF EXISTS (SELECT 1 FROM pg_publication WHERE pubname = 'pulse_events_cdc')
       AND NOT EXISTS (
           SELECT 1 FROM pg_publication_rel pr
             JOIN pg_publication p ON p.oid = pr.prpubid
            WHERE p.pubname = 'pulse_events_cdc'
              AND pr.prrelid = 'public.cerberus_session_holds'::regclass) THEN
        ALTER PUBLICATION pulse_events_cdc ADD TABLE cerberus_session_holds;
    END IF;
END;
$$;
