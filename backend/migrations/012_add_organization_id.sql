-- * Add organization_id to sites table (Strict Mode)
ALTER TABLE sites ADD COLUMN IF NOT EXISTS organization_id UUID;
CREATE INDEX IF NOT EXISTS idx_sites_organization_id ON sites(organization_id);

-- * Note: In a real production migration with data, you would UPDATE existing rows here
-- * before adding the NOT NULL constraint.
-- * ALTER TABLE sites ALTER COLUMN organization_id SET NOT NULL;
