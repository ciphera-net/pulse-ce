-- Rollback for 170: the outbox is pulse-local spool state; dropping it loses
-- only undelivered produce requests (each one re-derivable from its source).
DROP TABLE IF EXISTS iris_outbox;
