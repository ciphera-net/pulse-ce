-- The claim leg of the Open Source programme (design doc §4c, ruling
-- 02-09-2026): approval mints a single-use claim token, mailed to the
-- applicant; claiming it while signed in attaches their organisation and
-- grants the plan with no operator involvement after the approve click.
--
-- claim_token_hash stores SHA-256(hex) of the token, never the token itself —
-- the mailbox holds the only copy of the capability, exactly like a password
-- reset. claimed_at is the single-use latch (the UPDATE is predicated on it
-- being NULL, the same decided-exactly-once shape as the decide flow).

ALTER TABLE opensource_applications
    ADD COLUMN claim_token_hash TEXT,
    ADD COLUMN claim_expires_at TIMESTAMPTZ,
    ADD COLUMN claimed_at TIMESTAMPTZ;

-- Lookup is by hash on the claim endpoint; partial, since only approved
-- applications ever carry one.
CREATE INDEX idx_opensource_applications_claim_token
    ON opensource_applications (claim_token_hash)
    WHERE claim_token_hash IS NOT NULL;
