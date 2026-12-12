-- * Migration 028: Change org_audit_log.id from UUID to TEXT for shorter IDs
-- * Rollback: 
-- * ALTER TABLE org_audit_log ALTER COLUMN id TYPE UUID USING id::uuid;
-- * ALTER TABLE org_audit_log ALTER COLUMN id SET DEFAULT gen_random_uuid();
ALTER TABLE org_audit_log ALTER COLUMN id TYPE TEXT;
ALTER TABLE org_audit_log ALTER COLUMN id DROP DEFAULT;
