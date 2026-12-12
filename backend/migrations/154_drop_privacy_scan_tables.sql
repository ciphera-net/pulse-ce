-- Migration 154: Drop the privacy scanner's tables — step 3 of 3 of the feature cut.
--
-- Ordering discipline (why this is a separate migration, deployed last):
-- consumer-before-producer. The frontend surface (pulse #384) and the backend
-- routes/handlers/permission (pulse-backend #362, migration 153) both reached
-- production and were verified before this drop — no code has referenced these
-- tables since #362 deployed, so the drop removes storage nothing can touch.
--
-- Data note: production held 4 privacy_scan_results rows at the 15-08 triage,
-- all from manual scans (the scheduled sweep was never wired — the due-list
-- functions had zero callers for the feature's whole life). The feature was
-- CUT (triage §4.12, ruled 24-08); the data goes with it.
--
-- The rollback file recreates the SCHEMA (103 + 111 combined) but not the data:
-- restoring the feature would be a fresh build, not a revert (migration 103
-- itself shipped without a rollback — this pair is the first reversible record
-- of the DDL).

SET lock_timeout = '5s';

DROP TABLE IF EXISTS privacy_scan_results;
DROP TABLE IF EXISTS privacy_scan_config;
