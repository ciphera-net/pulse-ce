-- Rollback for 179_applications_kind.sql
--
-- Drops the programme discriminator. Any startup application already in the
-- table becomes indistinguishable from an open-source one, so this is a
-- rollback to run only while every row is still the default.

ALTER TABLE opensource_applications DROP COLUMN IF EXISTS kind;
