-- Rollback for 137 — drop the full-sync trigger column. The application must
-- roll back FIRST: 137-era code selects the column in every connection read.
--
-- What IS lost: pending full-sync requests. Re-applying 137 re-requests them.
-- bunny_geo_data is untouched in both directions (137 deliberately does not
-- drop it — see the forward file's expand/contract note).

SET lock_timeout = '5s';

ALTER TABLE bunny_connections DROP COLUMN IF EXISTS full_sync_requested_at;

DELETE FROM schema_migrations WHERE filename = '137_bunny_cdn_data_layer.sql';
