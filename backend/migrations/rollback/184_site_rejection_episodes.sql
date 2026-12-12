-- Rollback for 184_site_rejection_episodes.sql.
-- The table is the ledger AND the dedup source: dropping it means a re-applied
-- 184 starts every site's episode again, and every open episode is announced a
-- second time under a new key. Only roll back before the producer has run live.
DROP TABLE IF EXISTS site_rejection_episodes;
