-- Rollback of 268_barry_follow_ups.sql. Only with the binary reverted first: Barry's routes read and write the column.
--
-- It deletes the follow-up questions stored with every turn; the questions and answers stay.
SET lock_timeout = '5s';
ALTER TABLE barry_turns DROP COLUMN IF EXISTS follow_ups;
