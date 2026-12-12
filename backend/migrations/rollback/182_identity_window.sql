-- Rollback 182. The dropped script_features keys are NOT restored: they were
-- decorative for five months before being cleared, and re-adding them would
-- re-create the "two settings, one of them dead" state the migration removed.
ALTER TABLE sites DROP CONSTRAINT IF EXISTS sites_identity_window_days_check;
ALTER TABLE sites DROP COLUMN IF EXISTS identity_window_days;
