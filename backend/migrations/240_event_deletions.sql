-- 240_event_deletions.sql — Phase 4 step 6 (an internal note
-- §4A.11): the Postgres record that comes BEFORE every whole-site deletion of stored events.
--
-- WHY. Today deleting a site deletes its events by foreign key: `DELETE FROM sites` cascades into
-- Postgres `events` (and the site's other rows), and pulse-cdc carries the deletes to pulse.events.
-- Once ClickHouse is the system of record (INGEST_TARGET=clickhouse, the ingest cut) Postgres holds no
-- events and nothing cascades into ClickHouse, so a deleted site's events would stay forever. The
-- deletion becomes a ClickHouse statement — and a ClickHouse statement can fail, or the process can
-- die before it runs, after the site row is already gone. So the fact "this site's events must go" is
-- written in Postgres first, in the deleting transaction itself, and the ClickHouse delete is a worker
-- that finishes it (internal/eventstore, deletions.go). Retention keeps its own, older record
-- (site_retention_state.events_purged_before, migration 217); this is the same rule for whole sites.
--
-- THE TRIGGER, not a call in each code path: a site row disappears through DeleteSite, the
-- soft-delete purge, DeleteSitesByOrganizationID and the foreign-key cascades from an organisation or
-- an account. A row-level AFTER DELETE trigger fires for every one of them, cascades included, inside
-- the same transaction — the record exists exactly when the site row is gone.
--
-- NO FOREIGN KEY on site_id: the record must outlive the row it describes.
--
-- BEFORE THE CUT the rows accumulate unprocessed (one per deleted site, a handful a month): pulse-cdc
-- still carries the cascade, and the worker runs only once ClickHouse is the system of record. At the
-- cut it processes the backlog, which costs one count per site (a site CDC already emptied has no rows
-- left to delete). A deleted site's rows are deleted whole whatever their versions, so the version
-- domains (CDC's WAL LSNs, the direct writer's nanoseconds) do not matter here.
--
-- LOCK: CREATE TRIGGER takes SHARE ROW EXCLUSIVE on sites, which waits for in-flight writes to sites
-- and blocks new ones while it waits; lock_timeout bounds it (the 06-10-2026 incident: an FK DROP held
-- sites for 103 s).
--
-- ROLLBACK: rollback/240_rollback_event_deletions.sql drops the trigger, its function and the table.
-- Safe while ClickHouse is not the system of record (nothing reads the table before the cut).

SET LOCAL lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS event_deletions (
    id           BIGSERIAL PRIMARY KEY,
    site_id      UUID NOT NULL,
    reason       TEXT NOT NULL CHECK (reason IN ('site_deleted', 'orphan')),
    recorded_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    completed_at TIMESTAMPTZ,
    deleted_rows BIGINT,
    attempts     INTEGER NOT NULL DEFAULT 0,
    last_error   TEXT
);

COMMENT ON TABLE event_deletions IS
    'Whole-site deletions of stored events, recorded before they run (a trigger on sites writes one per deleted site; the orphan sweep writes the rest). completed_at is set once pulse.events holds no row of the site. Phase 4 §4A.11.';

-- One pending record per site: a second delete path for the same site (a cascade after an explicit
-- delete, a sweep finding it again) adds nothing to do.
CREATE UNIQUE INDEX IF NOT EXISTS event_deletions_one_pending_per_site
    ON event_deletions (site_id) WHERE completed_at IS NULL;

CREATE OR REPLACE FUNCTION record_site_event_deletion() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO event_deletions (site_id, reason) VALUES (OLD.id, 'site_deleted')
    ON CONFLICT (site_id) WHERE completed_at IS NULL DO NOTHING;
    RETURN OLD;
END;
$$;

DROP TRIGGER IF EXISTS sites_record_event_deletion ON sites;
CREATE TRIGGER sites_record_event_deletion
    AFTER DELETE ON sites
    FOR EACH ROW EXECUTE FUNCTION record_site_event_deletion();
