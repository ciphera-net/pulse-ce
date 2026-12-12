ALTER TABLE sites ADD COLUMN deleted_at TIMESTAMPTZ DEFAULT NULL;
CREATE INDEX idx_sites_deleted_at ON sites (deleted_at) WHERE deleted_at IS NOT NULL;
