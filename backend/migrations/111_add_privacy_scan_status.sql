-- Migration 111: Record scan outcome on privacy_scan_results
--
-- Until now a row was written ONLY when a scan succeeded, so a failed manual or
-- scheduled scan was indistinguishable from one still running — the latest/history
-- endpoints simply had nothing to show. Add a nullable status enum plus a nullable
-- error_message so a failure is persisted and reportable.
--
-- Both columns are additive and nullable. Existing rows stay NULL, which the
-- application interprets as a legacy success (only successes were ever inserted).
-- New rows set status explicitly ('success' or 'failed'); no sentinel values.

ALTER TABLE privacy_scan_results
    ADD COLUMN IF NOT EXISTS status TEXT
        CHECK (status IN ('success', 'failed'));

ALTER TABLE privacy_scan_results
    ADD COLUMN IF NOT EXISTS error_message TEXT;
