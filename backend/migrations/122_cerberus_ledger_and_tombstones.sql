-- Cerberus: record what the detector did, and stop restores erasing their own evidence.
--
-- TWO PROBLEMS, ONE MIGRATION.
--
-- 1. A RESTORE IS CURRENTLY AN ERASURE. RestoreFromQuarantine copies the rows back into `events`
--    and then DELETEs them from `quarantined_events`, so a restored row becomes byte-identical to
--    one that was never quarantined. Nobody — not us, not a customer, not a future adopter — can
--    measure how often the detector was wrong, because the record of it being wrong is deleted by
--    the act of correcting it. Every false-positive figure ever produced for this system is a
--    floor for that reason. `restored_at` turns the delete into a tombstone.
--
-- 2. A RESTORED ROW IS INVISIBLE. Migration 118 added `quarantined_events.excluded` as nullable
--    with no default and no backfill, and it is NULL on 14,461 of 14,490 rows (99.8%, measured
--    2026-08-10). The restore is `INSERT INTO events (… excluded …) SELECT … excluded …`, so those
--    NULLs land in `events` — and every product read tests `excluded = false`, including
--    GetRealtimeVisitorsCount, the dashboard aggregates, the daily_stats rollup and the partial
--    index. `NULL = false` is NULL, not true.
--
--    So a customer restores their traffic and NOTHING COMES BACK. It is latent rather than
--    realised only because reconciliation has never actually rescued anything on the instant path
--    — `events` holds 0 NULL rows today. The moment the ledger makes restores routine, this stops
--    being latent. It is fixed here, before anything advertises reversibility.

-- ---------------------------------------------------------------------------
-- 1. Tombstones
-- ---------------------------------------------------------------------------

ALTER TABLE quarantined_events ADD COLUMN IF NOT EXISTS restored_at TIMESTAMPTZ;

-- * Which mechanism gave the row back. Distinguishing an operator's decision from an automatic
-- * reconciliation matters: a rising `reconciliation` rate means a detector is convicting people
-- * who then prove themselves human, which is the signal that a rule is wrong.
ALTER TABLE quarantined_events ADD COLUMN IF NOT EXISTS restore_basis TEXT;

CREATE INDEX IF NOT EXISTS idx_quarantine_live
    ON quarantined_events (site_id, quarantined_at DESC)
    WHERE restored_at IS NULL;

-- ---------------------------------------------------------------------------
-- 2. The excluded backfill — see problem 2 above
-- ---------------------------------------------------------------------------

UPDATE quarantined_events SET excluded = false WHERE excluded IS NULL;

-- * So a row written after this migration cannot reintroduce the NULL. The application also
-- * COALESCEs on the restore path; both, because the column outlives any one writer.
ALTER TABLE quarantined_events ALTER COLUMN excluded SET DEFAULT false;

-- ---------------------------------------------------------------------------
-- 3. The decision ledger
-- ---------------------------------------------------------------------------

-- Every decision the detector takes AND every reversal, appended, never updated in place.
--
-- This is the artefact that makes precision measurable rather than estimated. It is also the
-- thing any future adopter of this engine needs and nobody has: without it, a detector can only
-- report what it currently believes, never what it believed and later withdrew.
CREATE TABLE IF NOT EXISTS cerberus_decisions (
    id             UUID PRIMARY KEY,
    site_id        UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    session_id     TEXT NOT NULL,
    event_id       UUID,

    -- quarantine | restore
    action         TEXT NOT NULL,
    -- the detector that decided, e.g. bot_ua, cobirth, fingerprint_forged_engagement
    rule_id        TEXT NOT NULL,
    -- instant | delayed | learned | backfill | manual | reconciliation
    method         TEXT NOT NULL,
    confidence     DOUBLE PRECISION,
    -- for action='restore': operator | reconciliation | expiry | rule_withdrawn
    restore_basis  TEXT,
    -- the evidence, as the rule stated it
    basis          JSONB NOT NULL DEFAULT '{}'::jsonb,

    decided_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_cerberus_decisions_site_time
    ON cerberus_decisions (site_id, decided_at DESC);
CREATE INDEX IF NOT EXISTS idx_cerberus_decisions_session
    ON cerberus_decisions (site_id, session_id);
CREATE INDEX IF NOT EXISTS idx_cerberus_decisions_rule
    ON cerberus_decisions (rule_id, decided_at DESC);
