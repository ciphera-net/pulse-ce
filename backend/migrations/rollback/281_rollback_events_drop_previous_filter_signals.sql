-- Rollback of 281_events_drop_previous_filter_signals.sql: the six columns come back, empty, with the types
-- migrations 116, 126a-e and 133 gave them. Revert the binary first, or the registry and the table disagree again.

SET LOCAL lock_timeout = '5s';

ALTER TABLE IF EXISTS events
	ADD COLUMN IF NOT EXISTS detection_score SMALLINT,
	ADD COLUMN IF NOT EXISTS ua_class TEXT,
	ADD COLUMN IF NOT EXISTS asn_class TEXT,
	ADD COLUMN IF NOT EXISTS referrer_source TEXT,
	ADD COLUMN IF NOT EXISTS signal_rev SMALLINT,
	ADD COLUMN IF NOT EXISTS ja4_class TEXT;
