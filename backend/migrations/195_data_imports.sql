-- 195: the shared analytics-import core (26-09-2026, PULSE-83 M1 / PULSE-97).
--
-- Importing history from another analytics tool (GA4 first, then Plausible, Umami,
-- Fathom, Simple Analytics and Matomo). Design and every ruling:
-- an internal note §3.2.
--
--   data_imports          one row per import: its state machine, the source's
--                         credential while the import is live (AES-GCM, ENCRYPTION_KEY),
--                         the plan and the resumable cursor.
--   imported_daily        per-day totals as the source counted them
--   imported_monthly      the source's month-level unique visitors (§3.6)
--   imported_acquisition  per-day acquisition tuples, kept raw beside Pulse's own
--                         hostname convention so the ONE channel classifier runs on them
--   imported_dimensions   per-day breakdowns
--   data_import_revocations
--                         every source credential the estate has stopped holding, until
--                         the worker has revoked it at its source
--   sites.import_through  the zero-cost skip for the read seam: NULL = no visible import
--
-- 🔑 IMPORTED DATA IS A DIFFERENT INSTRUMENT AND IS STORED APART. Nothing that watches live
-- traffic (billing, Cerberus, the aggregator, trafficwatch, page decay, install health)
-- reads these tables, and first_event_at / last_event_at are never touched.
--
-- 🔑 EVERY CHILD CARRIES (import_id, site_id) UNDER A COMPOSITE FOREIGN KEY to
-- data_imports(id, site_id), so a row can never name another site than its import's. The
-- review found a bare, denormalised site_id unenforced in the first draft.
--
-- 🔑 DELETING AN IMPORT IS status = 'cancelled' + a batched row delete by the worker, so a
-- multi-million-row delete never holds one long lock. The partial unique index is what lets a
-- site import again while a cancelled import's rows are still being deleted.
--
-- 🔑 A CREDENTIAL IS NEVER FORGOTTEN WITHOUT BEING QUEUED FOR REVOCATION, AND THE QUEUE IS
-- WRITTEN BY TRIGGERS, NOT BY EACH PATH. Whenever data_imports.encrypted_credential goes from
-- a value to NULL (finish, fail, cancel, expiry, erasure, a soft delete) or a row holding one
-- is deleted (a site, workspace or account cascade, or a path not yet written), the old value
-- lands in data_import_revocations IN THE SAME TRANSACTION. The worker revokes it at the source
-- afterwards and only then deletes the queue row. The review's finding: nulling the credential
-- and revoking it from memory afterwards meant a pod killed between the two left a live grant
-- (a Google refresh token) that nothing could ever find again. The migration 192 precedent
-- (sites_forget_in_mcp_grants): a trigger covers every path, including one nobody remembered.
--
-- FAST: every new table is empty, and the sites column is nullable with no default, which is a
-- catalogue-only change. lock_timeout bounds the brief ACCESS EXCLUSIVE lock it needs.
--
-- ROLLBACK. rollback/195_data_imports.sql drops all of this. It does NOT revoke the live
-- credentials the rows hold, nor the ones still queued: cancel every live import through the
-- product and let the worker drain data_import_revocations to empty before running it.

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS data_imports (
    id                    UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    site_id               UUID NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
    -- * 'ga4' first; each adapter adds its value, validated in Go (the registry), not here.
    source                TEXT NOT NULL,
    status                TEXT NOT NULL CHECK (status IN
                            ('awaiting_property', 'pending', 'running', 'waiting', 'completed', 'failed', 'cancelled')),
    -- * Erasure NULLs this and never deletes the row: the row cascades every imported row
    -- * (SeverDataImportConnector, the deliberate opposite of DeleteGSCConnectionsByConnector).
    connected_by_user_id  UUID,
    -- * e.g. the Google account's address. Customer-visible on the import row only, and never
    -- * in an audit payload: it came from Google's API (Limited Use) and operators read the log.
    source_account_label  TEXT,
    -- * AES-GCM under ENCRYPTION_KEY: a refresh token or an API key. NULL once the import ends.
    encrypted_credential  BYTEA,
    source_property_id    TEXT,
    source_property_name  TEXT,
    -- * The source's reporting zone: the calendar every imported date is on. Imported dates are
    -- * stored as the source counted them, never re-bucketed (the bing_daily/gsc_daily precedent).
    source_timezone       TEXT,
    source_options        JSONB NOT NULL DEFAULT '{}',
    range_start           DATE,
    range_end             DATE,             -- inclusive
    -- * The instant of the first native human pageview when the plan was made (NULL = none). An
    -- * INSTANT, not a day, so a later site-timezone change cannot break the no-overlap invariant.
    native_start_at       TIMESTAMPTZ,
    -- * The ordered steps. It may GROW: a sampled chunk is replaced by its weeks.
    plan_json             JSONB,
    cursor_step           INT NOT NULL DEFAULT 0,
    -- * 🔴 ALWAYS reset to 0 in the same statement that advances cursor_step, or a large step's
    -- * leftover offset makes the next step look finished before it fetches anything.
    cursor_offset         BIGINT NOT NULL DEFAULT 0,
    steps_total           INT,
    next_attempt_at       TIMESTAMPTZ,
    -- * The last time this import moved: its plan stored, a page applied, a step split. Per
    -- * IMPORT, so PulseDataImportStuck can name one stuck import beside a sibling that keeps
    -- * progressing (an estate-wide counter cannot: any progress anywhere masks it).
    progressed_at         TIMESTAMPTZ,
    -- * awaiting_property only: connect + 1 h, after which the worker revokes and cancels.
    expires_at            TIMESTAMPTZ,
    attempts              INT NOT NULL DEFAULT 0,
    -- * A stable code the UI maps to words (design §3.8).
    error_code            TEXT,
    -- * sampled / other_row / thresholded, per report.
    flags                 JSONB NOT NULL DEFAULT '{}',
    created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    started_at            TIMESTAMPTZ,
    finished_at           TIMESTAMPTZ,
    -- * cancelled only: when the batched delete found none of its imported rows left. Nothing
    -- * can write rows to a cancelled import, so the purge never needs to look at it again.
    rows_purged_at        TIMESTAMPTZ,
    -- * The target of the children's composite foreign key.
    UNIQUE (id, site_id),
    -- * "No credential" is NULL, never an empty value: the revocation triggers queue any
    -- * non-NULL credential they see forgotten, and an empty one could only be abandoned.
    CONSTRAINT data_imports_credential_not_empty
        CHECK (encrypted_credential IS NULL OR octet_length(encrypted_credential) > 0)
);

-- * v1: at most one non-cancelled import per site.
CREATE UNIQUE INDEX IF NOT EXISTS data_imports_one_per_site
    ON data_imports (site_id) WHERE status <> 'cancelled';

-- * The worker's per-tick reads (the due list, the expiry sweep, the health gauges every replica
-- * reads every 10 s) all filter on a live status. There is no retention purge on this table, so
-- * finished rows accumulate for ever; these two partial indexes keep each tick's reads in
-- * proportion to the imports that are live or still being purged, never to all of history.
CREATE INDEX IF NOT EXISTS data_imports_live
    ON data_imports (status, next_attempt_at)
    WHERE status IN ('awaiting_property', 'pending', 'running', 'waiting');
CREATE INDEX IF NOT EXISTS data_imports_cancelled_unpurged
    ON data_imports (finished_at)
    WHERE status = 'cancelled' AND rows_purged_at IS NULL;

CREATE TABLE IF NOT EXISTS imported_daily (
    import_id               UUID NOT NULL,
    site_id                 UUID NOT NULL,
    FOREIGN KEY (import_id, site_id) REFERENCES data_imports (id, site_id) ON DELETE CASCADE,
    date                    DATE NOT NULL,
    visitors                INT NOT NULL,       -- the source's per-day unique count (GA: totalUsers)
    visits                  INT NOT NULL,       -- GA: sessions
    pageviews               INT NOT NULL,       -- GA: screenPageViews (web streams only)
    -- * Stored as the source reported them and not displayed (ruling D2: counts only), so a
    -- * later display change needs no re-import.
    src_bounces             INT,
    src_engagement_seconds  BIGINT,
    PRIMARY KEY (import_id, date)
);

CREATE TABLE IF NOT EXISTS imported_monthly (
    import_id   UUID NOT NULL,
    site_id     UUID NOT NULL,
    FOREIGN KEY (import_id, site_id) REFERENCES data_imports (id, site_id) ON DELETE CASCADE,
    month       DATE NOT NULL,
    visitors    INT NOT NULL,
    full_month  BOOLEAN NOT NULL,
    PRIMARY KEY (import_id, month)
);

CREATE TABLE IF NOT EXISTS imported_acquisition (
    import_id          UUID NOT NULL,
    site_id            UUID NOT NULL,
    FOREIGN KEY (import_id, site_id) REFERENCES data_imports (id, site_id) ON DELETE CASCADE,
    date               DATE NOT NULL,
    -- * Pulse's HOSTNAME convention ('google.com', 'Direct', 'Shared Link'), design §3.4.
    referrer           TEXT NOT NULL,
    -- * NULL unless the source saw a real tag; medium normalised.
    utm_source         TEXT,
    utm_medium         TEXT,
    utm_campaign       TEXT,
    src_source         TEXT NOT NULL,
    src_medium         TEXT NOT NULL,
    src_campaign       TEXT NOT NULL,
    src_channel_group  TEXT NOT NULL,
    visitors           INT NOT NULL,
    visits             INT NOT NULL,
    pageviews          INT NOT NULL,
    PRIMARY KEY (import_id, date, src_source, src_medium, src_campaign, referrer)
);

CREATE TABLE IF NOT EXISTS imported_dimensions (
    import_id  UUID NOT NULL,
    site_id    UUID NOT NULL,
    FOREIGN KEY (import_id, site_id) REFERENCES data_imports (id, site_id) ON DELETE CASCADE,
    date       DATE NOT NULL,
    dimension  TEXT NOT NULL CHECK (dimension IN
                 ('page', 'entry_page', 'exit_page', 'country', 'region', 'city', 'device',
                  'browser', 'os', 'language', 'screen_resolution')),
    -- * The country code for region and city; '' otherwise.
    parent     TEXT NOT NULL DEFAULT '',
    -- * '(other)' is kept as a real row; '(not set)' maps to the dimension's Unknown (§3.4).
    value      TEXT NOT NULL,
    visitors   INT NOT NULL,
    visits     INT,
    pageviews  INT,
    PRIMARY KEY (import_id, dimension, date, parent, value)
);

CREATE INDEX IF NOT EXISTS imported_dimensions_read ON imported_dimensions (site_id, dimension, date);
CREATE INDEX IF NOT EXISTS imported_acquisition_read ON imported_acquisition (site_id, date);

-- * The revocation queue. A row is a credential Pulse no longer holds anywhere else and has not
-- * yet revoked at its source; the worker deletes it once the source has answered. NO foreign
-- * key, on purpose: the import row it came from may already be gone (a cascade queued it), and
-- * this row must outlive it. It names no person: import_id and source are all a revoke needs.
CREATE TABLE IF NOT EXISTS data_import_revocations (
    id                    UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    import_id             UUID NOT NULL,
    source                TEXT NOT NULL,
    -- * Sealed exactly as it was on the import row (AES-GCM, ENCRYPTION_KEY).
    encrypted_credential  BYTEA NOT NULL,
    attempts              INT NOT NULL DEFAULT 0,
    -- * Due now when queued. A claim moves it a lease ahead, so a worker that dies mid-revoke
    -- * leaves it to be retried rather than lost.
    next_attempt_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_at            TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS data_import_revocations_due ON data_import_revocations (next_attempt_at);

CREATE OR REPLACE FUNCTION data_imports_queue_revocation() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO data_import_revocations (import_id, source, encrypted_credential)
    VALUES (OLD.id, OLD.source, OLD.encrypted_credential);
    RETURN NULL;
END;
$$;

-- * A credential FORGOTTEN (a value → NULL). A rotation (a value → another value) is NOT
-- * queued: for Google, revoking the old token of a grant revokes the grant itself, which the
-- * running import is still using.
DROP TRIGGER IF EXISTS data_imports_revoke_forgotten_credential ON data_imports;
CREATE TRIGGER data_imports_revoke_forgotten_credential
    AFTER UPDATE OF encrypted_credential ON data_imports
    FOR EACH ROW
    WHEN (OLD.encrypted_credential IS NOT NULL AND NEW.encrypted_credential IS NULL)
    EXECUTE FUNCTION data_imports_queue_revocation();

-- * A row DELETED while it still holds one: every cascade from sites, whichever path ran it.
DROP TRIGGER IF EXISTS data_imports_revoke_deleted_credential ON data_imports;
CREATE TRIGGER data_imports_revoke_deleted_credential
    AFTER DELETE ON data_imports
    FOR EACH ROW
    WHEN (OLD.encrypted_credential IS NOT NULL)
    EXECUTE FUNCTION data_imports_queue_revocation();

-- * The read seam's skip test (§3.5 rule 1): NULL = no visible import, so the ~every site that
-- * never imports pays one column read. Set on completion (range_end) and on a failure that kept
-- * rows; cleared, in the same transaction, when the import is cancelled or deleted.
ALTER TABLE sites ADD COLUMN IF NOT EXISTS import_through DATE;
