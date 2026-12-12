-- 171_drop_notifications_v1.sql — Phase 2 R2 (spec §12 M9 / §15 S11).
--
-- The single governed path has been live since R1 (31-08-2026): every
-- producer writes Iris, every read proxies Iris, and the M2 quiesce proof
-- showed 117 minutes of byte-identical counts AND xmin high-water on all of
-- these tables — R1 removed every writer. The escape hatch is the M3 cold
-- snapshot schema `notif_snapshot_31_08_2026` (verified count-identical,
-- 8/8 tables), which lives until Phase 7's cleanup; behind it, CNPG PITR.
--
-- ⚠️ SIX tables, not the spec's "seven" (a recorded miscount):
-- notification_webhooks and report_schedules deliberately SURVIVE to
-- Phase 7 (§5.5/§10). Order: children first, events last (the FK parent).
-- deliveries BEFORE receipts — deliveries carries the FK onto receipts
-- (caught by running this against the real local schema, not by reading it).
DROP TABLE IF EXISTS notification_deliveries;
DROP TABLE IF EXISTS notification_receipts;
DROP TABLE IF EXISTS notification_digest_sends;
DROP TABLE IF EXISTS notification_category_settings;
DROP TABLE IF EXISTS notification_preferences;
DROP TABLE IF EXISTS notification_events;
