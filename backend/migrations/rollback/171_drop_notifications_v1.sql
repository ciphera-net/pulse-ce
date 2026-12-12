-- Rollback for 171: NOT a re-create from DDL — the durable restore path is
-- the M3 snapshot (spec §12.2): CREATE TABLE public.x AS TABLE
-- notif_snapshot_31_08_2026.x per table, then re-create the FK/index sets
-- from migration 092 (kept verbatim there), then redeploy the pre-R1 sha.
-- This file intentionally refuses to fabricate empty tables: an empty
-- notification_receipts that LOOKS restored is worse than an absent one.
SELECT 1; -- no-op; see the snapshot-restore procedure above
