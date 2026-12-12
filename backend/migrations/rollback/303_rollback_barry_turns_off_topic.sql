-- Rollback for 303_barry_turns_off_topic.sql. Puts back 267's outcome CHECK with its four values. The declined questions
-- saved since 303 ('off_topic' turns) would fail it, so they are deleted first: the history goes back to what it was
-- before 303, when a declined question was never kept. The table is locked before the delete, so no declined question
-- saved in between can make the new CHECK fail. A binary from before 303 still tries to save declined questions (since
-- 02-12-2026); after this rollback those saves are refused and logged again, as they were before 303, and the question
-- is still declined and given back.
--
-- USAGE (manual, never applied by cmd/migrate):
--   psql -d your_database -f migrations/rollback/303_rollback_barry_turns_off_topic.sql
SET lock_timeout = '5s';

BEGIN;

LOCK TABLE barry_turns IN ACCESS EXCLUSIVE MODE;

DELETE FROM barry_turns WHERE outcome = 'off_topic';

ALTER TABLE barry_turns DROP CONSTRAINT IF EXISTS barry_turns_outcome_check;
ALTER TABLE barry_turns ADD CONSTRAINT barry_turns_outcome_check
    CHECK (outcome IN ('answered', 'limit', 'cut_off', 'error'));

COMMIT;
