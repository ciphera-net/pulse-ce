-- Rollback of 255_dittofeed_messages_already_in_iris.sql. Only with the binary reverted first: the chokepoint writes
-- already_in_iris rows. Those rows are deleted here (each is a message Iris already held, nothing was sent for it; a
-- repeat of its fact is routed again, as before 255), then the CHECK goes back to its three outcomes.
SET lock_timeout = '5s';
DELETE FROM dittofeed_messages WHERE outcome = 'already_in_iris';
ALTER TABLE dittofeed_messages DROP CONSTRAINT IF EXISTS dittofeed_messages_outcome_check;
ALTER TABLE dittofeed_messages ADD CONSTRAINT dittofeed_messages_outcome_check
    CHECK (outcome IN ('produced', 'skipped', 'fallback'));
