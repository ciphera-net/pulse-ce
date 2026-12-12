-- Rollback for 131 — return the constraint to NOT VALID.
--
-- ⚠️ THE CLAMPED VALUES ARE NOT RESTORABLE PER ROW, and that is stated rather than hidden. The
-- original scores were 1.2 (x2), 1.2666666666666666 (x1) and 1.6666666666666667 (x11); which row
-- carried which is not recorded anywhere, because the values are artefacts of an unclamped
-- `Score / 15.0` and no consumer reads them.
--
-- What this rollback does restore is the ABILITY to hold an impossible score again, by
-- de-validating the constraint. It does not re-introduce the landmine: NOT VALID is enforced on
-- every INSERT and UPDATE regardless, which is the whole finding behind migration 131.

SET lock_timeout = '5s';

ALTER TABLE quarantined_events DROP CONSTRAINT IF EXISTS confidence_score_is_a_probability;
ALTER TABLE quarantined_events
    ADD CONSTRAINT confidence_score_is_a_probability
    CHECK (confidence_score >= 0 AND confidence_score <= 1) NOT VALID;
