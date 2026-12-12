-- Rollback 123: remove the verdict lifecycle and its materialised scope.
--
-- ⚠️ THIS DISCARDS EVIDENCE, and more of it than it looks. Dropping cerberus_verdict_scope destroys
-- the record of which sessions a verdict took AND which of them were individually rebutted — so a
-- verdict that was partially reversed becomes indistinguishable from one that was never
-- challenged. Dropping cerberus_verdicts destroys the grounds, the expiry and the engine/rulepack
-- version that says which code reached the conclusion.
--
-- Safe to run only while nothing has enforced through these tables. Once a conviction is marked on
-- `events` by cerberus_verdict_id (migration 124), the FK is what makes the mark reversible; drop
-- these tables after that and the marks become orphaned integers nobody can release. Roll back 124
-- FIRST.
--
-- The confidence_score CHECK is dropped rather than reverted because there is nothing to revert to:
-- it was NOT VALID, so it constrained no existing row and rewrote nothing.

DROP INDEX IF EXISTS idx_cerberus_scope_session;
DROP TABLE IF EXISTS cerberus_verdict_scope;

DROP INDEX IF EXISTS idx_cerberus_verdicts_live;
DROP INDEX IF EXISTS idx_cerberus_verdicts_subject;
DROP TABLE IF EXISTS cerberus_verdicts;

ALTER TABLE quarantined_events DROP CONSTRAINT IF EXISTS confidence_score_is_a_probability;
