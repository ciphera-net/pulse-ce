-- CDN page rebuild data layer (decisions D1/D2/D4, 14-08-2026).
--
-- D1/D4 — full-history re-sync trigger, mirroring
-- gsc_connections.full_sync_requested_at. The syncer widens its fetch window
-- to the full backfill depth while this is set, and clears it only after a
-- pass with ZERO row errors and full chunk coverage (a partial pass must
-- keep the request alive — the gsc_daily watermark lesson).
--
-- The UPDATE below requests that full pass for every existing connection:
-- every error_3xx/4xx/5xx value written before this migration is a fabricated
-- zero (FetchStatistics never passed loadErrors=true, and Bunny returns the
-- error charts zero-filled without it). The re-sync pass rewrites history with
-- real error counts and extends coverage to the D4 backfill depth.
--
-- D2 — bunny_geo_data is DEAD but deliberately NOT dropped here. The table
-- was wrong three independent ways (POPs mislabeled as countries, requests
-- hardcoded 0, overlapping range aggregates multiply-counted by range
-- queries) and regions are now served live from Bunny by
-- GET /sites/:id/bunny/regions. But migrations run in the NEW pod's
-- initContainer while the OLD pod is still serving (RollingUpdate,
-- maxUnavailable 0): dropping the table here would 500 the old pod's
-- /bunny/top-countries, disconnect and reset paths for the whole rollout
-- window. Expand/contract: the old read path is kept alive for exactly one
-- release, and the DROP ships in the NEXT release's migration once no
-- deployed code references the table.

SET lock_timeout = '5s';

ALTER TABLE bunny_connections
    ADD COLUMN IF NOT EXISTS full_sync_requested_at TIMESTAMPTZ;

UPDATE bunny_connections SET full_sync_requested_at = NOW();
