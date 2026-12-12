-- Rollback for 178: return the eleven partition functions to SECURITY INVOKER, the state
-- these migrations shipped and the state pulse_staging was measured in on 04-09-2026.
--
-- Only sensible if the forward migration itself misfired. Reverting it re-breaks monthly
-- partition creation for every caller that is not pulse_owner — which is every caller in
-- production, because the app connects on a Vault dynamic credential — and re-arms the
-- deploy failure described in the forward file.

ALTER FUNCTION public.create_monthly_partition()
    SECURITY INVOKER RESET search_path;
ALTER FUNCTION public.create_monthly_partition(integer)
    SECURITY INVOKER RESET search_path;
ALTER FUNCTION public.create_monthly_partition_quarantine(integer)
    SECURITY INVOKER RESET search_path;
ALTER FUNCTION public.create_monthly_partition_gsc(integer)
    SECURITY INVOKER RESET search_path;
ALTER FUNCTION public.create_monthly_partition_gsc_countries(integer)
    SECURITY INVOKER RESET search_path;
ALTER FUNCTION public.create_monthly_partition_gsc_devices(integer)
    SECURITY INVOKER RESET search_path;

ALTER FUNCTION public.drop_expired_partitions(integer)
    SECURITY INVOKER RESET search_path;
ALTER FUNCTION public.drop_expired_partitions_quarantine(integer)
    SECURITY INVOKER RESET search_path;
ALTER FUNCTION public.drop_expired_partitions_gsc(integer)
    SECURITY INVOKER RESET search_path;
ALTER FUNCTION public.drop_expired_partitions_gsc_countries(integer)
    SECURITY INVOKER RESET search_path;
ALTER FUNCTION public.drop_expired_partitions_gsc_devices(integer)
    SECURITY INVOKER RESET search_path;
