-- Rollback for 149_site_captures.sql
--
-- Loses only derived imagery; the next capture sweep (or performance check,
-- on a backend that still dual-writes) recreates it.

DROP TABLE IF EXISTS site_captures;
