-- 201: imported events and goals history (28-09-2026, PULSE-120 M12).
--
-- Design: an internal note §3.12m12 (M12-a) as corrected by the
-- build contract §3.12m12b.1.
--
-- One row per (import, source day, SOURCE event name): how many times the tool counted the event that
-- day, and how many people fired it when the tool says (NULL when it does not: Simple Analytics has no
-- unique signal on events). `name` is the Pulse event name the customer chose for it on the confirm
-- step (a valid Pulse name, or the cardinality cap's literal '(other)'); `source_name` is the tool's
-- own label, cleaned and capped at 200 characters, kept so a later remap is an UPDATE, not a
-- re-import. The read (GetGoalCounts) sums by `name`.
--
-- 🔑 THE PRIMARY KEY IS (import_id, date, source_name), NOT (import_id, date, name) (§3.12m12b.1
-- corrects M12-a). Two source events may map to one Pulse name ("Signup" and "Signup (mobile)" →
-- signup); with `name` in the key their rows would collide, and one of the two source names would be
-- lost. It leads with import_id, like the other four imported tables, so the purger's per-import
-- delete is an index range.
--
-- 🔑 THE COMPOSITE FOREIGN KEY to data_imports(id, site_id), ON DELETE CASCADE, as the other four:
-- a row can never name another site than its import's.
--
-- 🔴 internal/database importedTables LISTS THIS TABLE. That hand-kept list is what the purger
-- empties after a cancel; a table missing from it keeps a deleted import's rows forever
-- (TestDataImportPurgeCoversEveryImportedTable reads the catalogue to hold it).
--
-- FAST: a new, empty table and its index. lock_timeout bounds the SHARE ROW EXCLUSIVE lock the
-- foreign key takes on data_imports.
--
-- ROLLBACK: rollback/201_imported_events.sql. Roll back the code that writes and reads it first.

SET lock_timeout = '5s';

CREATE TABLE IF NOT EXISTS imported_events (
    import_id    UUID NOT NULL,
    site_id      UUID NOT NULL,
    FOREIGN KEY (import_id, site_id) REFERENCES data_imports (id, site_id) ON DELETE CASCADE,
    date         DATE NOT NULL,
    -- * The Pulse event name (native ingest's charset, at most 64), or the cap's bucket '(other)'.
    name         TEXT NOT NULL CHECK (name = '(other)' OR (name ~ '^[a-zA-Z0-9_]+$' AND length(name) <= 64)),
    source_name  TEXT NOT NULL CHECK (char_length(source_name) BETWEEN 1 AND 200),
    visitors     INT CHECK (visitors >= 0),
    count        INT NOT NULL CHECK (count >= 0),
    PRIMARY KEY (import_id, date, source_name)
);

-- * The goals read: one site's imported events in a day range, summed by name.
CREATE INDEX IF NOT EXISTS imported_events_read ON imported_events (site_id, date, name);
