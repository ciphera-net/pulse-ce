-- * Rename plan_tier to plan_id so schema matches backend (idempotent: only if plan_tier exists).
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM information_schema.columns
        WHERE table_schema = current_schema() AND table_name = 'organizations' AND column_name = 'plan_tier'
    ) THEN
        ALTER TABLE organizations RENAME COLUMN plan_tier TO plan_id;
    END IF;
END $$;