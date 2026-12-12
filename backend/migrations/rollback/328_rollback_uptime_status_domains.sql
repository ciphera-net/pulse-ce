-- Rollback of 328_uptime_status_domains.sql: drops domain_seen_at. The code that reads and writes it (the connector
-- cmd/status-domains and the setup popup's save, internal/database/uptime_status_domains.go and
-- uptime_status_pages.go) must be rolled back first, and the pulse-status-domains CronJob suspended, or their
-- statements will error. The domains and their states stay (migration 324's columns).

SET LOCAL lock_timeout = '5s';

ALTER TABLE uptime_status_pages
  DROP COLUMN IF EXISTS domain_seen_at;
