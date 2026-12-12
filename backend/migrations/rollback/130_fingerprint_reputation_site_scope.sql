-- Rollback for 130 — return fingerprint_reputation to a cross-tenant key.
--
-- It truncates for the same reason the forward migration does, and the reason is stronger here:
-- collapsing site-scoped rows back onto `(fp_hash)` would have to SUM counters across customers,
-- which is the cross-tenant correlation being reconstructed by the rollback of the change that
-- removed it. The rollup rebuilds the old shape on its next pass from `events`.
--
-- ⚠️ RUNNING THIS RESTORES A PROCESSING THAT A LEGITIMATE-INTERESTS ASSESSMENT FOUND UNJUSTIFIED
-- (`an internal note`), and it falsifies the
-- published policy sentence "We do not engage in cross-site tracking" again. It is here because a
-- migration without a rollback is not reversible, not because reversing is advisable.

SET lock_timeout = '5s';

TRUNCATE TABLE fingerprint_reputation;

DROP INDEX IF EXISTS idx_fp_reputation_site_action;

ALTER TABLE fingerprint_reputation DROP CONSTRAINT IF EXISTS fingerprint_reputation_pkey;
ALTER TABLE fingerprint_reputation DROP COLUMN IF EXISTS site_id;
ALTER TABLE fingerprint_reputation ADD PRIMARY KEY (fp_hash);
