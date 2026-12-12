-- Rollback of 278_site_ingest_drops_bot_reasons.sql. Revert the binary first: a running pod that records a bot_*
-- reason would fail its flush against the narrower CHECK. The bot reasons' counts are deleted, since the old CHECK
-- refuses them.

SET lock_timeout = '5s';

DELETE FROM site_ingest_drops WHERE reason IN ('bot_known_bot', 'bot_automation', 'bot_datacenter', 'bot_impossible_device');
ALTER TABLE site_ingest_drops DROP CONSTRAINT IF EXISTS site_ingest_drops_reason_check;
ALTER TABLE site_ingest_drops ADD CONSTRAINT site_ingest_drops_reason_check CHECK (reason IN (
	'retired_event',
	'over_hard_ceiling',
	'site_rate_limit',
	'session_rate_limit',
	'session_dedup',
	'page_rule_exclude',
	'quarantined',
	'test_traffic'
));
