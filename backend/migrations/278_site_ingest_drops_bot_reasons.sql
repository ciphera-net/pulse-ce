-- 278_site_ingest_drops_bot_reasons.sql: the bot filter's request rules (Cerberus v2, internal/botfilter) count the
-- page views they filter at ingest here, one reason per rule: bot_known_bot, bot_automation, bot_datacenter and
-- bot_impossible_device. A filtered page view is counted and never stored (design
-- an internal note §11); this table is where its count lives. A filtered click or
-- custom event is refused too and counted only in the metric.
--
-- The reasons are operator taxonomy like 'quarantined': no site owner sees them as a cause
-- (internal/ingestdrops/causes.go publishes three reasons, none of these). The Settings page shows the counts
-- under the rules' own names.
--
-- LOCK: the CHECK is replaced NOT VALID, which takes ACCESS EXCLUSIVE on this small counters table only for the
-- catalog change, then validated under SHARE UPDATE EXCLUSIVE, which lets the flusher keep writing. Bounded below.
--
-- ROLLBACK: rollback/278_rollback_site_ingest_drops_bot_reasons.sql (the binary reverted first).

SET lock_timeout = '5s';

ALTER TABLE site_ingest_drops DROP CONSTRAINT IF EXISTS site_ingest_drops_reason_check;
ALTER TABLE site_ingest_drops ADD CONSTRAINT site_ingest_drops_reason_check CHECK (reason IN (
	'retired_event',
	'over_hard_ceiling',
	'site_rate_limit',
	'session_rate_limit',
	'session_dedup',
	'page_rule_exclude',
	'quarantined',
	'test_traffic',
	'bot_known_bot',
	'bot_automation',
	'bot_datacenter',
	'bot_impossible_device'
)) NOT VALID;
ALTER TABLE site_ingest_drops VALIDATE CONSTRAINT site_ingest_drops_reason_check;
