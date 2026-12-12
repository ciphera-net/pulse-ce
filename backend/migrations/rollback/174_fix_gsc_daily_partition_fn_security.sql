-- Rollback for 174: restore the (broken) SECURITY INVOKER behaviour migration
-- 132 shipped. Only sensible if the forward migration itself misfired —
-- reverting this re-breaks monthly gsc_daily partition creation for every
-- non-owner caller.

ALTER FUNCTION public.create_monthly_partition_gsc_daily(integer)
    SECURITY INVOKER RESET search_path;

ALTER FUNCTION public.drop_expired_partitions_gsc_daily(integer)
    SECURITY INVOKER RESET search_path;
