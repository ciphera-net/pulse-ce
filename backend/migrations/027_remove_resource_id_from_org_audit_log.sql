-- * Migration 027: Remove resource_id from org_audit_log
ALTER TABLE org_audit_log DROP COLUMN IF EXISTS resource_id;
