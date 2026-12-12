-- rollback/228_rollback_cerberus_session_holds.sql — reverts 228_cerberus_session_holds.sql.
-- Run only with CERBERUS_SESSION_HOLDS off (or the binary reverted): every Cerberus writer syncs
-- this table when the flag is on and fails without it. ClickHouse's pulse.conviction_holds is left
-- as it is; nothing reads it until the read switch (design §6), and pulse-cdc creates it again.

SET lock_timeout = '5s';

DO $$
BEGIN
    IF to_regclass('public.cerberus_session_holds') IS NOT NULL
       AND EXISTS (
           SELECT 1 FROM pg_publication_rel pr
             JOIN pg_publication p ON p.oid = pr.prpubid
            WHERE p.pubname = 'pulse_events_cdc'
              AND pr.prrelid = 'public.cerberus_session_holds'::regclass) THEN
        ALTER PUBLICATION pulse_events_cdc DROP TABLE cerberus_session_holds;
    END IF;
END;
$$;

DROP TABLE IF EXISTS cerberus_session_holds;
