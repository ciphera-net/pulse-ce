-- 268_barry_follow_ups.sql — the follow-up questions offered under an answer from Barry, the AI analyst (PUL-78, round
-- 7; plan an internal note §4b).
--
-- barry_turns.follow_ups: the two or three questions written for a person to ask next after an answer, as a JSON array
-- of strings, so a reopened conversation shows them as they were first offered. NULL when none were written (a
-- question that did not end in an answer, a follow-up call that failed, every turn before this column). They are
-- written from the question and its answer, so they are the same kind of data as the row's answer: kept 30 days and
-- deleted with the row (the purge, the person's erasure, the site's deletion).
--
-- LOCK: one nullable column without a default, and a CHECK that every existing row passes (all NULL): ACCESS EXCLUSIVE
-- on barry_turns for a scan of a small table, bounded by lock_timeout.
--
-- ROLLBACK: rollback/268_rollback_barry_follow_ups.sql (the binary reverted first).

SET lock_timeout = '5s';

ALTER TABLE barry_turns ADD COLUMN IF NOT EXISTS follow_ups JSONB
    CHECK (follow_ups IS NULL OR jsonb_typeof(follow_ups) = 'array');
