-- Rollback for 168_gsc_connected_by.sql — drops the connector attribution.
-- After this, G17 (unerasable gsc_connections.google_email) is open again.
SET lock_timeout = '5s';
ALTER TABLE gsc_connections DROP COLUMN IF EXISTS connected_by_user_id;
