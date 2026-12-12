-- 255_dittofeed_messages_already_in_iris.sql — a fourth outcome for a routed message (plan
-- an internal note, Follow-ups, "A fact Iris already holds must not run a
-- Dittofeed journey").
--
--   already_in_iris  the chokepoint found the message's dedup key already stored in Iris before its first route, so it
--                    recorded the message delivered and wrote no outbox row: no journey runs, nothing is sent. Without
--                    it, a notifier re-producing a STANDING fact starts a run whose produce Iris answers as a duplicate
--                    (measured 06-11-2026: once per standing fact when its wave is released, and again after every
--                    30-day purge), and Dittofeed records a send that never happened.
--
-- 🔑 The CHECK is replaced, not widened in place (a CHECK has no ALTER), as 241 does for event_deletions. Idempotent:
-- a second run finds the new definition and does nothing.
--
-- LOCK: ACCESS EXCLUSIVE on dittofeed_messages for the DROP and ADD (a handful of rows to check); nothing else.
--
-- ROLLBACK: rollback/255_rollback_dittofeed_messages_already_in_iris.sql (the binary reverted first).

SET lock_timeout = '5s';

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_constraint
                WHERE conname = 'dittofeed_messages_outcome_check' AND conrelid = 'dittofeed_messages'::regclass
                  AND pg_get_constraintdef(oid) NOT LIKE '%already_in_iris%') THEN
        ALTER TABLE dittofeed_messages DROP CONSTRAINT dittofeed_messages_outcome_check;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint
                    WHERE conname = 'dittofeed_messages_outcome_check' AND conrelid = 'dittofeed_messages'::regclass) THEN
        ALTER TABLE dittofeed_messages ADD CONSTRAINT dittofeed_messages_outcome_check
            CHECK (outcome IN ('produced', 'skipped', 'fallback', 'already_in_iris'));
    END IF;
END;
$$;
