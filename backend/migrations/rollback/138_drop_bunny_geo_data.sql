-- Rollback for 138 — recreate bunny_geo_data in its 050 shape.
--
-- The table comes back EMPTY: the DROP discarded rows that were already
-- known-garbage (see the forward file) and nothing has written the table
-- since migration 137, so there is no data to restore and no code in any
-- deployable release that reads it. This exists so the schema can step back
-- cleanly, not to resurrect the feature.

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS bunny_geo_data (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    date DATE NOT NULL,
    country_code TEXT NOT NULL,
    bandwidth BIGINT NOT NULL DEFAULT 0,
    requests BIGINT NOT NULL DEFAULT 0,
    CONSTRAINT idx_bunny_geo_data_unique UNIQUE (site_id, date, country_code)
);

CREATE INDEX IF NOT EXISTS idx_bunny_geo_data_site_date ON bunny_geo_data (site_id, date);

DELETE FROM schema_migrations WHERE filename = '138_drop_bunny_geo_data.sql';
