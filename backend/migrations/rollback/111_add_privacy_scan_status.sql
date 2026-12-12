-- Rollback for 111_add_privacy_scan_status.sql
-- Drops the scan-outcome columns. Safe: both are additive and nullable, so no
-- data other than the outcome annotations is lost.

ALTER TABLE privacy_scan_results DROP COLUMN IF EXISTS error_message;
ALTER TABLE privacy_scan_results DROP COLUMN IF EXISTS status;
