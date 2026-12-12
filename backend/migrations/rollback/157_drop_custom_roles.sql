-- Rollback for 157 — THE DELETED ROWS ARE NOT RESTORED. A DELETE cannot be
-- reversed by a script; the migration header records what production held
-- (one test-artifact role, zero members, zero keys, one site grant). The
-- pre-157 backup is the recovery path if it ever matters. This file only
-- unmarks the migration.

DELETE FROM schema_migrations WHERE filename = '157_drop_custom_roles.sql';
