-- 178_partition_fns_security_definer.sql — the remaining eleven partition functions.
--
-- Migration 174 fixed exactly two of the thirteen partition functions
-- (create_monthly_partition_gsc_daily and drop_expired_partitions_gsc_daily) after they
-- paged on 01-09-2026, and its comment records that every SIBLING measured
-- prosecdef = t on PRODUCTION at the time. That was true of production and only of
-- production: the other eleven were repaired there by hand, and nothing in this
-- migrations tree ever made them so.
--
-- Measured 04-09-2026, the same query against both databases:
--
--     pulse          13 of 13 partition functions  SECURITY DEFINER, search_path pinned
--     pulse_staging   2 of 13                      (the two migration 174 wrote)
--
-- So `pulse_staging` is what a database built from these migrations actually looks like,
-- and it is the broken shape. It bit within the hour: migration 177 (engaged_duration)
-- could not deploy to staging because `ALTER TABLE events ADD COLUMN` cascades to every
-- partition, and December's two partitions were owned by the APP role — the running
-- service had minted them through create_monthly_partition(), which, without
-- SECURITY DEFINER, creates tables as its CALLER. The migrator runs `SET ROLE pulse_owner`
-- and pulse_owner is not a member of the app role, so it could not touch them:
--
--     pq: must be owner of table events_y2026m12
--
-- The init container crash-looped, the rollout hit ProgressDeadlineExceeded and the deploy
-- step failed. Nothing was down — the previous pod kept serving — but the deploy could not
-- land until the two partitions were reassigned by hand as `postgres`.
--
-- This is the [[a-rebuild-is-not-a-restore]] class exactly as 174 described it, and it
-- recurs on a schedule: the app mints next month's partitions on a month boundary, so the
-- FIRST migration after each boundary fails again. A restore of postgres-main, or any new
-- environment built from this tree, starts in the broken state with no signal until a
-- migration happens to touch a partitioned table.
--
-- SECURITY DEFINER without a pinned search_path is a privilege-escalation surface, so the
-- two move together here exactly as they do in 174 and in every sibling's live definition
-- (`search_path=public, pg_temp`).
--
-- ⚠️ WHAT THIS MIGRATION CANNOT DO. It fixes who future partitions belong to. Partitions
-- ALREADY created by an app role stay mis-owned, and pulse_owner cannot reassign them
-- (ownership transfer requires membership in the current owner, or superuser). Repairing
-- those is a one-line superuser statement per table:
--
--     ALTER TABLE events_yYYYYmMM OWNER TO pulse_owner;
--
-- Production had none to repair (13/13 tables measured pulse_owner on 04-09-2026);
-- pulse_staging's events_y2026m12 and quarantined_events_y2026m12 were repaired by hand
-- that day. Check with:
--
--     SELECT tablename, tableowner FROM pg_tables
--      WHERE schemaname='public' AND (tablename LIKE 'events%' OR tablename LIKE 'quarantined_events%')
--        AND tableowner <> 'pulse_owner';

ALTER FUNCTION public.create_monthly_partition()
    SECURITY DEFINER SET search_path = public, pg_temp;
ALTER FUNCTION public.create_monthly_partition(integer)
    SECURITY DEFINER SET search_path = public, pg_temp;
ALTER FUNCTION public.create_monthly_partition_quarantine(integer)
    SECURITY DEFINER SET search_path = public, pg_temp;
ALTER FUNCTION public.create_monthly_partition_gsc(integer)
    SECURITY DEFINER SET search_path = public, pg_temp;
ALTER FUNCTION public.create_monthly_partition_gsc_countries(integer)
    SECURITY DEFINER SET search_path = public, pg_temp;
ALTER FUNCTION public.create_monthly_partition_gsc_devices(integer)
    SECURITY DEFINER SET search_path = public, pg_temp;

ALTER FUNCTION public.drop_expired_partitions(integer)
    SECURITY DEFINER SET search_path = public, pg_temp;
ALTER FUNCTION public.drop_expired_partitions_quarantine(integer)
    SECURITY DEFINER SET search_path = public, pg_temp;
ALTER FUNCTION public.drop_expired_partitions_gsc(integer)
    SECURITY DEFINER SET search_path = public, pg_temp;
ALTER FUNCTION public.drop_expired_partitions_gsc_countries(integer)
    SECURITY DEFINER SET search_path = public, pg_temp;
ALTER FUNCTION public.drop_expired_partitions_gsc_devices(integer)
    SECURITY DEFINER SET search_path = public, pg_temp;
