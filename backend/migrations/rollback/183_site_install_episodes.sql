-- Rollback 183. Safe: the table is a ledger the notifier rebuilds from
-- sites.last_event_at on its next pass; losing it costs at most one duplicate
-- "went quiet" notification per currently-silent site after re-apply.
DROP TABLE IF EXISTS site_install_episodes;
