-- * Drops the users table from the Pulse database.
-- * User identity is managed by ciphera-id; Pulse uses JWT claims only.
-- * This table may exist if ciphera-id migrations were run against this DB by mistake (separate DBs setup).
DROP TABLE IF EXISTS users CASCADE;
