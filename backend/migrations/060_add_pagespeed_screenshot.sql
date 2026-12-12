-- * Add screenshot column to pagespeed_checks for storing final-screenshot base64 data
ALTER TABLE pagespeed_checks ADD COLUMN IF NOT EXISTS screenshot TEXT;
