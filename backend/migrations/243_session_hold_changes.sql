-- 243_session_hold_changes.sql — Phase 4 §4A.15 (an internal note):
-- the record of every change to a session hold, so ClickHouse pulse.conviction_holds can be kept by
-- pulse-backend itself once pulse-cdc is retired.
--
-- WHY. Every analytics read hides a convicted session through ClickHouse pulse.conviction_holds (the
-- Phase 3 read switch), and since the ingest cut the hold IS the conviction. Until now the only thing
-- that copied cerberus_session_holds into ClickHouse was pulse-cdc, on the same publication as
-- `events`. Retiring pulse-cdc (its slot and the publication) needs another carrier, and it must see
-- EVERY change: the conviction writers, retention (DeleteSessionHoldsBefore), the pre-cut sync, an
-- operator's SQL, and the ON DELETE CASCADE from `sites` when a site is deleted.
--
-- THE TRIGGER, not a call in each code path, for the same reason as migration 240: a row-level AFTER
-- trigger fires for every one of them, cascades included, inside the writing transaction, so the
-- record exists exactly when the change is committed. It records only WHICH hold changed and the range
-- it had BEFORE the change (NULL for an insert): the carrier (internal/holdsmirror) reads the hold's
-- CURRENT row when it copies it, so the order in which records commit never matters, and the old range
-- is what lets it mark the per-day state of the days the hold no longer covers.
--
-- NO FOREIGN KEY on site_id: the record of a cascaded delete must outlive the site it describes (the
-- ClickHouse hold still has to be tombstoned).
--
-- BEFORE THE CUT pulse-cdc still carries the holds and the carrier only trims records older than
-- 7 days. Staging writes no hold (CERBERUS_SESSION_HOLDS off), so the trigger never fires there.
--
-- LOCK: CREATE TRIGGER takes SHARE ROW EXCLUSIVE on cerberus_session_holds, which waits for an open
-- transaction that wrote a hold and blocks hold writes while it waits; lock_timeout bounds it.
--
-- ROLLBACK: rollback/243_rollback_session_hold_changes.sql drops the trigger, its function and the
-- table. Safe while pulse-cdc still carries the holds; after it is retired, rolling back stops every
-- hold change from reaching ClickHouse.

SET LOCAL lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS cerberus_session_hold_changes (
    id         BIGSERIAL   PRIMARY KEY,
    site_id    UUID        NOT NULL,
    session_id TEXT        NOT NULL,
    -- The hold's range before the change; NULL when the change created it.
    old_first_at TIMESTAMPTZ,
    old_last_at  TIMESTAMPTZ,
    changed_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);

COMMENT ON TABLE cerberus_session_hold_changes IS
    'One row per change to cerberus_session_holds (written by a trigger, cascades included), until internal/holdsmirror has copied the hold''s current state to ClickHouse pulse.conviction_holds. Phase 4 §4A.15.';

CREATE OR REPLACE FUNCTION record_session_hold_change() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        INSERT INTO cerberus_session_hold_changes (site_id, session_id) VALUES (NEW.site_id, NEW.session_id);
        RETURN NEW;
    END IF;
    INSERT INTO cerberus_session_hold_changes (site_id, session_id, old_first_at, old_last_at)
    VALUES (OLD.site_id, OLD.session_id, OLD.first_at, OLD.last_at);
    IF TG_OP = 'UPDATE' AND (NEW.site_id, NEW.session_id) IS DISTINCT FROM (OLD.site_id, OLD.session_id) THEN
        INSERT INTO cerberus_session_hold_changes (site_id, session_id) VALUES (NEW.site_id, NEW.session_id);
    END IF;
    RETURN NULL;
END;
$$;

DROP TRIGGER IF EXISTS cerberus_session_holds_record_change ON cerberus_session_holds;
CREATE TRIGGER cerberus_session_holds_record_change
    AFTER INSERT OR UPDATE OR DELETE ON cerberus_session_holds
    FOR EACH ROW EXECUTE FUNCTION record_session_hold_change();
