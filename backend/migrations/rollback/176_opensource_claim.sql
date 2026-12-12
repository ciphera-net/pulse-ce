DROP INDEX IF EXISTS idx_opensource_applications_claim_token;
ALTER TABLE opensource_applications
    DROP COLUMN IF EXISTS claim_token_hash,
    DROP COLUMN IF EXISTS claim_expires_at,
    DROP COLUMN IF EXISTS claimed_at;
