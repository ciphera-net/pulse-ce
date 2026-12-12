-- 197: every import is marked with its kind (27-09-2026, PULSE-83 M2 / PULSE-107).
--
-- Design: an internal note §3.12b, decisions M2-a and M2-b.
--
-- data_imports.kind is how an import reaches its source: 'oauth' (GA4) and 'api_key' (Matomo) are
-- PULLED by the worker; 'upload_aggregate' (Plausible, Fathom) and 'upload_raw' (Umami, Simple
-- Analytics) are PUSHED by the customer's browser, one batch at a time. A kind is a property of the
-- source (internal/dataimport/sourceid.KindOf is the one map), but the worker's SQL needs it cheaply,
-- on the row, so it is stored once at creation and never changes.
--
-- 🔑 WHY A COLUMN AND NOT A NEW STATUS. The worker had no notion of kind. ListDueDataImports picks
-- each organization's HEAD import — an already started one before a queued one — and a running
-- upload would have been that head for as long as the customer took to upload, starving a sibling
-- site's pull import in the same organization; the worker would also have stepped it (FetchStep)
-- every tick. The worker's queries now exclude the upload kinds. A status outside the runnable set
-- would have had to be added to every guarded statement instead.
--
-- BACKFILL. Production and staging hold no import (no adapter has shipped), but the backfill is
-- written to be correct: each known source id maps to its kind, exactly as sourceid.KindOf does
-- (TestTheMigrationBackfillsEveryKindLikeKindOf pins the two together). A row naming a source this
-- map does not know STOPS the migration rather than being guessed into a kind: pull and upload
-- imports are treated differently by the worker, and a wrong guess would either step an upload or
-- starve an organization. Delete or relabel such a row by hand, then re-run.
--
-- INDEX. None. The worker's reads filter on a live status first, and data_imports_live (migration
-- 195) already bounds them to the live rows; the kind test is a filter on those few rows.
-- TestDataImportWorkerReadsAreServedByPartialIndexes pins that the kind-filtered head and the
-- abandoned-upload sweep are still served by it over years of finished history.
--
-- FAST: data_imports is empty in production. lock_timeout bounds the brief ACCESS EXCLUSIVE lock.
--
-- ROLLBACK. rollback/197_data_imports_kind.sql drops the column. Safe only while no upload import
-- exists: without the column the worker would treat an upload as a pull import again.

SET lock_timeout = '5s';

ALTER TABLE data_imports ADD COLUMN IF NOT EXISTS kind TEXT;

DO $$
DECLARE
    unknown TEXT;
BEGIN
    SELECT string_agg(DISTINCT source, ', ') INTO unknown
      FROM data_imports
     WHERE kind IS NULL
       AND source NOT IN ('ga4', 'matomo', 'plausible', 'fathom', 'umami', 'simple_analytics');
    IF unknown IS NOT NULL THEN
        RAISE EXCEPTION 'data_imports holds rows of sources with no known kind (%): delete or relabel them, then re-run migration 197', unknown;
    END IF;
END
$$;

UPDATE data_imports SET kind = CASE source
    WHEN 'ga4'              THEN 'oauth'
    WHEN 'matomo'           THEN 'api_key'
    WHEN 'plausible'        THEN 'upload_aggregate'
    WHEN 'fathom'           THEN 'upload_aggregate'
    WHEN 'umami'            THEN 'upload_raw'
    WHEN 'simple_analytics' THEN 'upload_raw'
END
WHERE kind IS NULL;

ALTER TABLE data_imports ALTER COLUMN kind SET NOT NULL;

ALTER TABLE data_imports DROP CONSTRAINT IF EXISTS data_imports_kind_known;
ALTER TABLE data_imports
    ADD CONSTRAINT data_imports_kind_known
    CHECK (kind IN ('oauth', 'api_key', 'upload_aggregate', 'upload_raw'));

COMMENT ON COLUMN data_imports.kind IS
    'How the import reaches its source, set once at creation from sourceid.KindOf: oauth and api_key are pulled by the worker; upload_aggregate and upload_raw are pushed by the customer''s browser in batches, and the worker never steps them (design 26-09-2026 §3.12b, M2-a/M2-b).';
