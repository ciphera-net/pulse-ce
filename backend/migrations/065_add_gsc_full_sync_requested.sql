ALTER TABLE gsc_connections
  ADD COLUMN IF NOT EXISTS full_sync_requested_at TIMESTAMPTZ;
