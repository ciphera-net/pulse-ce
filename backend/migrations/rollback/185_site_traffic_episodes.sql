-- Rollback for 185. The table is written only by internal/trafficwatch and read
-- by nothing else, so dropping it loses the episode ledger and nothing more.
--
-- ⚠️ Dropping it does NOT un-send anything. Notifications already produced live
-- in Iris, and their dedup keys reference days that will no longer exist here —
-- so a re-enable after a rollback opens fresh episodes and Iris's own unique
-- index on (product, dedup_key) is what still stops a duplicate card.
DROP TABLE IF EXISTS site_traffic_episodes;
