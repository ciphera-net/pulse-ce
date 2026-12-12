-- 229: imported history's mirror version (PUL-17, Phase 2 of the one-transactional / one-analytical
-- split; design an internal note §3.3 "The version").
--
-- WHAT IT IS. data_imports.mirror_version is a counter the database itself moves whenever a write
-- changes a row the site's VISIBLE import exposes: an imported_* row on a day at or before
-- sites.import_through (imported_monthly: a month whose last day is at or before it). The ClickHouse
-- mirror (internal/analytics/chimport) copies one immutable generation per
-- (import_id, sites.import_through, mirror_version), and a read uses a generation only when its triple
-- is the one the request's own import scope holds (database.visibleImport reads the version in the
-- same statement as the bound). So a write to an exposed row changes the key in the transaction that
-- makes it; the next request misses, Postgres serves it (counted), and the reconciler copies the new
-- version. Nothing in the application has to remember to bump it.
--
-- WHY A TRIGGER AND NOT CODE. Today no writer touches an exposed row: every write stays inside its own
-- step's days (internal/dataimport/upload/pipeline.go) and a partial bound stops before the earliest
-- unfinished step (setPartialImportThrough). That is an invariant of code paths, and migration 201
-- keeps `source_name` precisely so a later remap is an UPDATE of exposed rows. A trigger holds for
-- every path, including one nobody has written yet; it does not REFUSE such a write, because refusing
-- would block the remap 201 plans rather than make it safe.
--
-- WHEN IT BUMPS. Statement-level AFTER INSERT / UPDATE / DELETE triggers with transition tables, one
-- trigger per event (Postgres refuses transition tables on a trigger with more than one event:
-- "transition tables cannot be specified for triggers with more than one event", measured on 16.14).
-- Each bumps the counter once per affected import when any changed row (old or new image) is on an
-- exposed day of a VISIBLE import — visibleImport's own predicate: status <> 'cancelled',
-- range_start set, sites.import_through set. Writes outside the exposed days do not bump it: a running
-- import's steps, a revived upload's later days, a straddling month, the cancelled-row purge and a
-- site-delete cascade (the site row is gone by the time the statement's triggers run). INSERT ... ON
-- CONFLICT DO UPDATE fires both the INSERT and the UPDATE trigger, each with its own transition rows.
--
-- WHY THE READ OF sites.import_through IS SAFE. Every writer of imported rows (ApplyDataImportStep,
-- ApplyDataImportBatch) takes the import's data_imports row lock FIRST (its guarded cursor UPDATE),
-- and every change of the bound (complete, fail, cancel) also updates that row first. A trigger
-- therefore never races a bound change of its own import: the two transactions serialise on the row.
-- A write that bypasses triggers (session_replication_role = replica, a disabled trigger, a hand-run
-- restore) is what the reconciler's drift check exists for.
--
-- COST. One join of the statement's transition rows (at most importUpsertChunk = 1,000 per upsert,
-- 50,000 per purge batch) to their sites row, plus a one-row UPDATE when it matches. Measured in the
-- as-built section of the design doc.
--
-- LOCKS. The column is NOT NULL with a constant default, a catalogue-only change on PG 11+ (no
-- rewrite), but ALTER TABLE ... ADD COLUMN takes ACCESS EXCLUSIVE on data_imports even when the column
-- exists; CREATE TRIGGER takes SHARE ROW EXCLUSIVE on its table. Every one of them is behind a catalog
-- check, so a RE-RUN takes no table lock at all (TestMigration229TakesNoLockWhenAlreadyApplied, the
-- 228 precedent). The first run's locks are bounded by lock_timeout below; data_imports and the five
-- imported_* tables are empty in production (0 rows, measured 04-10-2026 and 10-10-2026).
--
-- ROLLBACK: rollback/229_rollback_imported_mirror_version.sql. Roll back the code first (the scope
-- reads the column), or turn CH_IMPORT_MIRROR and CH_READ_IMPORTED off.

SET lock_timeout = '5s';

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM information_schema.columns
         WHERE table_schema = 'public' AND table_name = 'data_imports' AND column_name = 'mirror_version') THEN
        ALTER TABLE data_imports ADD COLUMN mirror_version BIGINT NOT NULL DEFAULT 0;
    END IF;
END;
$$;

-- The four dated tables (imported_daily, imported_acquisition, imported_dimensions, imported_events):
-- a row is exposed when its date is at or before the bound. imported_mirror_old / imported_mirror_new
-- are the trigger's transition tables; a statement only ever references the ones its event defines
-- (PL/pgSQL plans each statement on its first execution, so the branch an INSERT trigger never takes
-- never resolves imported_mirror_old).
CREATE OR REPLACE FUNCTION imported_mirror_bump_dated() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        UPDATE data_imports di SET mirror_version = di.mirror_version + 1
         WHERE di.status <> 'cancelled' AND di.range_start IS NOT NULL
           AND di.id IN (SELECT r.import_id FROM imported_mirror_new r JOIN sites s ON s.id = r.site_id
                          WHERE s.import_through IS NOT NULL AND r.date <= s.import_through);
    ELSIF TG_OP = 'DELETE' THEN
        UPDATE data_imports di SET mirror_version = di.mirror_version + 1
         WHERE di.status <> 'cancelled' AND di.range_start IS NOT NULL
           AND di.id IN (SELECT r.import_id FROM imported_mirror_old r JOIN sites s ON s.id = r.site_id
                          WHERE s.import_through IS NOT NULL AND r.date <= s.import_through);
    ELSE
        UPDATE data_imports di SET mirror_version = di.mirror_version + 1
         WHERE di.status <> 'cancelled' AND di.range_start IS NOT NULL
           AND di.id IN (SELECT r.import_id FROM (
                             SELECT import_id, site_id, date FROM imported_mirror_old
                             UNION ALL
                             SELECT import_id, site_id, date FROM imported_mirror_new) r
                           JOIN sites s ON s.id = r.site_id
                          WHERE s.import_through IS NOT NULL AND r.date <= s.import_through);
    END IF;
    RETURN NULL;
END;
$$;

-- imported_monthly: a month is exposed when its LAST day is at or before the bound — exactly the
-- months the mirror copies, and the only ones the read's whole-month rule can use.
CREATE OR REPLACE FUNCTION imported_mirror_bump_monthly() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        UPDATE data_imports di SET mirror_version = di.mirror_version + 1
         WHERE di.status <> 'cancelled' AND di.range_start IS NOT NULL
           AND di.id IN (SELECT r.import_id FROM imported_mirror_new r JOIN sites s ON s.id = r.site_id
                          WHERE s.import_through IS NOT NULL
                            AND (r.month + interval '1 month' - interval '1 day')::date <= s.import_through);
    ELSIF TG_OP = 'DELETE' THEN
        UPDATE data_imports di SET mirror_version = di.mirror_version + 1
         WHERE di.status <> 'cancelled' AND di.range_start IS NOT NULL
           AND di.id IN (SELECT r.import_id FROM imported_mirror_old r JOIN sites s ON s.id = r.site_id
                          WHERE s.import_through IS NOT NULL
                            AND (r.month + interval '1 month' - interval '1 day')::date <= s.import_through);
    ELSE
        UPDATE data_imports di SET mirror_version = di.mirror_version + 1
         WHERE di.status <> 'cancelled' AND di.range_start IS NOT NULL
           AND di.id IN (SELECT r.import_id FROM (
                             SELECT import_id, site_id, month FROM imported_mirror_old
                             UNION ALL
                             SELECT import_id, site_id, month FROM imported_mirror_new) r
                           JOIN sites s ON s.id = r.site_id
                          WHERE s.import_through IS NOT NULL
                            AND (r.month + interval '1 month' - interval '1 day')::date <= s.import_through);
    END IF;
    RETURN NULL;
END;
$$;

-- The fifteen triggers, each behind a pg_trigger check (CREATE TRIGGER locks its table even when an
-- identical trigger exists). Names: <table>_mirror_<ins|upd|del>.
DO $$
DECLARE
    tbl  TEXT;
    fn   TEXT;
BEGIN
    FOREACH tbl IN ARRAY ARRAY['imported_daily', 'imported_monthly', 'imported_acquisition',
                               'imported_dimensions', 'imported_events'] LOOP
        fn := CASE WHEN tbl = 'imported_monthly' THEN 'imported_mirror_bump_monthly' ELSE 'imported_mirror_bump_dated' END;
        IF NOT EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid = format('public.%I', tbl)::regclass
                          AND tgname = tbl || '_mirror_ins') THEN
            EXECUTE format('CREATE TRIGGER %I AFTER INSERT ON %I REFERENCING NEW TABLE AS imported_mirror_new '
                           'FOR EACH STATEMENT EXECUTE FUNCTION %I()', tbl || '_mirror_ins', tbl, fn);
        END IF;
        IF NOT EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid = format('public.%I', tbl)::regclass
                          AND tgname = tbl || '_mirror_upd') THEN
            EXECUTE format('CREATE TRIGGER %I AFTER UPDATE ON %I REFERENCING OLD TABLE AS imported_mirror_old '
                           'NEW TABLE AS imported_mirror_new FOR EACH STATEMENT EXECUTE FUNCTION %I()',
                           tbl || '_mirror_upd', tbl, fn);
        END IF;
        IF NOT EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid = format('public.%I', tbl)::regclass
                          AND tgname = tbl || '_mirror_del') THEN
            EXECUTE format('CREATE TRIGGER %I AFTER DELETE ON %I REFERENCING OLD TABLE AS imported_mirror_old '
                           'FOR EACH STATEMENT EXECUTE FUNCTION %I()', tbl || '_mirror_del', tbl, fn);
        END IF;
    END LOOP;
END;
$$;
