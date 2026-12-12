-- * Migration 026: Add actor_email to org_audit_log for display (Option B)
ALTER TABLE org_audit_log ADD COLUMN IF NOT EXISTS actor_email TEXT;
