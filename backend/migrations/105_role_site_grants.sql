ALTER TABLE organization_roles ADD COLUMN site_scoped BOOLEAN NOT NULL DEFAULT FALSE;

ALTER TABLE organization_roles
  ADD CONSTRAINT chk_builtin_not_site_scoped
  CHECK (NOT (is_builtin = TRUE AND site_scoped = TRUE));

CREATE TABLE role_site_grants (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id UUID NOT NULL,
    role_id         UUID NOT NULL REFERENCES organization_roles(id) ON DELETE CASCADE,
    site_id         UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (role_id, site_id)
);

CREATE INDEX idx_rsg_role ON role_site_grants (role_id);
CREATE INDEX idx_rsg_site ON role_site_grants (site_id);
CREATE INDEX idx_rsg_org  ON role_site_grants (organization_id);
