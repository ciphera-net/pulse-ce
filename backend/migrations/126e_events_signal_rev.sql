-- signal_rev: which version of the derivation logic wrote this row's signals.
--
-- A monotone integer, bumped whenever ClassifyUA, the ASN table format or the referrer provenance
-- mapping changes SEMANTICS. Two bytes per row, and it turns archaeology into `GROUP BY
-- signal_rev`: without it, "did this column change because traffic changed or because we
-- deployed?" is unanswerable, which is the ambiguity that left one audit finding open for a month.
--
-- 0 IS RESERVED for "written by a backfill, not observed at ingest".
--
-- 🔑 IT MUST BE UNGATED — written even when a site has device-info collection switched off — or
-- one of the three states below becomes unrepresentable:
--
--   ua_class IS NULL AND signal_rev IS NULL      the row predates this migration; never classified
--   ua_class IS NULL AND signal_rev IS NOT NULL  the derivation RAN and was gated off by the site
--   ua_class = 'unknown'                         a UA was present and matched nothing
--
-- Collapsing the first two — which is what a gated signal_rev does — makes "we never looked" and
-- "we looked and were told not to record it" the same value. That distinction is the difference
-- between a coverage gap and a customer's setting.

SET lock_timeout = '5s';

ALTER TABLE events ADD COLUMN IF NOT EXISTS signal_rev SMALLINT;
