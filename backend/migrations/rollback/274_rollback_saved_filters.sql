-- Rollback of 274_saved_filters.sql. Revert the binary first: the saved-filters routes read this table.
SET lock_timeout = '5s';

DROP TABLE IF EXISTS saved_filters;
