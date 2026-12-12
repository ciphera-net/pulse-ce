-- 303_barry_turns_off_topic.sql: a question Analyst declines stays in the person's history (07-12-2026, PUL-78).
--
-- Since 02-12-2026 a question that is not about the site or Pulse is declined before the model answers it
-- (internal/barry/topic.go) and saved as a turn with the outcome 'off_topic' (internal/barry OutcomeOffTopic), so the
-- person finds it in their history with the sentence that says why. The outcome CHECK that 267 wrote inline allows only
-- 'answered', 'limit', 'cut_off' and 'error', so every such save was refused: the handler logged it, answered with saved
-- false, and the declined question was gone from the history. This replaces the CHECK with one that also allows
-- 'off_topic'. A saved declined question never reaches the model again: a follow-up in the same conversation leaves it
-- out (internal/api/barry_handlers.go).
--
-- The CHECK is 267's inline column constraint, which Postgres named barry_turns_outcome_check. The drop and the add run
-- in the one transaction cmd/migrate gives this file, so the table is never without it. Adding it scans the table to
-- check the rows it holds (141 rows, 608 kB on 07-12-2026; turns are deleted after 30 days), and every row passes,
-- since the new list contains the old one.
--
-- LOCK: ACCESS EXCLUSIVE on barry_turns for the drop and that scan of a small table, bounded below.
--
-- ROLLBACK: rollback/303_rollback_barry_turns_off_topic.sql.

SET LOCAL lock_timeout = '5s';

ALTER TABLE barry_turns DROP CONSTRAINT IF EXISTS barry_turns_outcome_check;
ALTER TABLE barry_turns ADD CONSTRAINT barry_turns_outcome_check
    CHECK (outcome IN ('answered', 'limit', 'cut_off', 'error', 'off_topic'));
