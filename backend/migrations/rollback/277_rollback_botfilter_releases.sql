-- Rollback of 277_botfilter_releases.sql. Revert the binary first: the bot filter's loop reads this table.

SET lock_timeout = '5s';

DROP TABLE IF EXISTS botfilter_releases;
