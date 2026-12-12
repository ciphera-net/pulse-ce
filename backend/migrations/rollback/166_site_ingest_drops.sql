-- Rollback for 166_site_ingest_drops.sql
--
-- Loses operational drop counters only: no visitor data, no customer-visible
-- data, and nothing is derived from this table. The Prometheus counter
-- `pulse_ingest_dropped_total` keeps the fleet-level signal either way; what is
-- lost is the per-site breakdown.

DROP TABLE IF EXISTS site_ingest_drops;
