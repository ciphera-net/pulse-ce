-- The stand-in `hll` type that shared migration 207 creates on a Postgres without the hll extension (the standard
-- Postgres an install runs on, an internal note §20 item 4). The two
-- columns that used it went with their tables in migrations 234 and 242, which run before this folder, so nothing
-- refers to it any more. Where the database does have the extension, `hll` is the extension's own type, which stays.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_type WHERE typname = 'hll' AND typtype = 'd') THEN
        DROP DOMAIN hll;
    END IF;
END $$;
