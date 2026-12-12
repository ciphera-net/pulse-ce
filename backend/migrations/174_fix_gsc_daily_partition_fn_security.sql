-- 174_fix_gsc_daily_partition_fn_security.sql — the September 1st partition pager.
--
-- Migration 132 (the 13-08 Search Console rebuild) created
-- create_monthly_partition_gsc_daily and drop_expired_partitions_gsc_daily
-- WITHOUT `SECURITY DEFINER` — the only two of the thirteen partition
-- functions shipped that way (measured live 01-09-2026: prosecdef=f on
-- exactly these two, t on all siblings). They therefore execute with the
-- CALLER's privileges, and the caller is the Vault dynamic credential, which
-- is not pulse_owner — so `CREATE TABLE ... PARTITION OF gsc_daily` inside
-- the function fails with `must be owner of table gsc_daily`.
--
-- It hid for 19 days because partitions were pre-created with headroom: the
-- defect only SURFACES when the manager needs to mint a new month, i.e. on
-- the first boot-tick of a month boundary. On 01-09-2026 every pulse-backend
-- pod start fired PartitionCreationFailed (7 emails between 19:48 and 20:54
-- UTC alone — one per fresh pod, because the alert cooldown is per-process),
-- and gsc_daily headroom sat pinned at 3 months while every sibling read 4.
--
-- The live database was repaired by hand the same evening with exactly the
-- statements below; this migration codifies it so a rebuilt or restored
-- database does not regress ([[a-rebuild-is-not-a-restore]] class). The
-- `SET search_path = public, pg_temp` matches what every sibling function
-- already pins — a SECURITY DEFINER function without a pinned search_path is
-- a privilege-escalation surface, so the two must move together.

ALTER FUNCTION public.create_monthly_partition_gsc_daily(integer)
    SECURITY DEFINER SET search_path = public, pg_temp;

ALTER FUNCTION public.drop_expired_partitions_gsc_daily(integer)
    SECURITY DEFINER SET search_path = public, pg_temp;
