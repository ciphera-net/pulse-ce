-- Rollback of 267_barry.sql. Only with the binary reverted first: Barry's routes read and write all three tables.
--
-- It deletes every team's notes for Barry, every person's history with Barry and the month's question counts. Barry
-- is a beta behind its flag, so nobody outside the beta loses anything.
SET lock_timeout = '5s';
DROP TABLE IF EXISTS barry_usage;
DROP TABLE IF EXISTS barry_turns;
DROP TABLE IF EXISTS barry_notes;
