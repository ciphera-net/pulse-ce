-- Rollback of 279_botfilter_manual_holds.sql. Revert the binary first: cmd/botfilter-settle -hold writes this table.

SET lock_timeout = '5s';

DROP TABLE IF EXISTS botfilter_manual_holds;
