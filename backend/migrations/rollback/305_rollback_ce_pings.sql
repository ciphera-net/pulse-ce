-- Rollback of 305_ce_pings.sql: the check-ins are counts only and nothing else reads them.
DROP TABLE IF EXISTS ce_pings;
