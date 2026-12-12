-- 236_secdef_functions_not_public.sql — SECURITY DEFINER functions are not executable by PUBLIC.
--
-- The partition functions run as their owner (SECURITY DEFINER), and PostgreSQL grants EXECUTE on
-- every new function to PUBLIC by default. create_monthly_partition_gsc_daily(integer) and
-- drop_expired_partitions_gsc_daily(integer) still carried that default, so any role able to
-- connect could run them as the owner — drop_expired_partitions_gsc_daily with a negative
-- retention drops every gsc_daily partition. The runtime role keeps EXECUTE through its own
-- explicit grant (the schema's default privileges for pulse_app), which this does not touch.
--
-- Applied by hand on production 10-10-2026 21:30 UTC as the immediate mitigation (record:
-- an internal note §8.1); this migration
-- makes it hold for a fresh or restored database. Idempotent: REVOKE of a privilege that is not
-- held is a no-op. Runs as the database's owner role (cmd/migrate sets <database>_owner where it
-- exists), so it covers exactly the functions that role owns, and makes the functions it creates
-- from now on non-executable by PUBLIC.
DO $$
DECLARE f regprocedure;
BEGIN
  FOR f IN
    SELECT p.oid::regprocedure FROM pg_proc p
     WHERE p.prosecdef AND p.proowner = (SELECT oid FROM pg_roles WHERE rolname = current_user)
       AND has_function_privilege('public', p.oid, 'EXECUTE')
  LOOP
    EXECUTE format('REVOKE EXECUTE ON FUNCTION %s FROM PUBLIC', f);
  END LOOP;
END $$;

ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC;
