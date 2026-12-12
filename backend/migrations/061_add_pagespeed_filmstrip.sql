-- * Add filmstrip column for page load progression screenshots
ALTER TABLE pagespeed_checks ADD COLUMN IF NOT EXISTS filmstrip JSONB;
