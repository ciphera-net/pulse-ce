-- Rollback for 175_opensource_applications.sql
--
-- Loses the Open Source programme's application record: who wrote in, what they
-- sent and what an operator decided. Nothing is derived from it — entitlements
-- live in organization_billing, and a grant already made survives untouched —
-- but the correspondence itself is not recoverable from anywhere else, so this
-- is a rollback to run only while the feature is still new enough that the
-- table is empty or the submissions are still in the hello@ inbox.

DROP TABLE IF EXISTS opensource_applications;
