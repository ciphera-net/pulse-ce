// Package chimport is imported history's ClickHouse mirror (PUL-17, Phase 2 of the one-transactional
// / one-analytical split): the pulse_imported database, the writer that fills it and the
// level-triggered reconciler that keeps them equal to Postgres.
//
// Design: an internal note §3.3 (option B) and its
// as-built section, which records where today's code made the build depart from the 04-10 text.
//
// THE MODEL. Postgres stays the source of truth for imported history: the import pipeline writes
// imported_* there, and nothing here changes that. For every VISIBLE import — the one
// database.visibleImport would answer for its site — the reconciler copies the rows the import
// exposes (every row on a day at or before sites.import_through) into ClickHouse as one immutable
// GENERATION, keyed by the triple (import_id, import_through, data_imports.mirror_version), and
// writes the generation's `ready` marker last. A read binds a generation only when its triple is
// exactly the one the request's own import scope holds (chdash.Client.ImportedGeneration); any
// other state — no copy yet, a copy of an older triple, a copy that failed its check — is a miss the
// request serves from Postgres, counted. Migration 229's triggers move mirror_version in the
// transaction of any write to an exposed row, so a stale copy can never match a request: it is the
// database, not a code path, that keeps the key honest. A periodic drift check catches only a write
// that bypassed the triggers.
//
// WHY A COPY AND NOT CDC. The design's §3.2: imported rows arrive in large transactions (a pulled
// step is up to 100,000 rows, a site delete cascades them all), and pulse-cdc buffers a whole
// transaction in memory while every dashboard waits on its watermark. A copy keeps imports entirely
// off the one consumer every dashboard depends on, and it recovers by itself: drop the tables and
// the next pass recreates and refills them.
//
// 🔴 ITS OWN DATABASE, NOT `pulse`, AND THAT IS A LIMITED USE CONTROL. Imported rows include data
// pulled from Google's APIs (GA4), which the import design keeps out of every operator surface
// (§3.9; internal/api's TestDataImportTablesAreUnreachableFromOperatorSurfaces holds it on the
// Postgres side). ClickHouse's operator login, pulse_reader (the db tunnel and GUI clients), holds
// SELECT ON pulse.* — a copy in `pulse` would be browsable by every operator. pulse_imported is
// granted to exactly two identities: the writer below and pulse_dashboard, the product's own read
// path; pulse_reader holds nothing on it.
//
// IDENTITY. pulse-backend's shared ClickHouse writer, pulse_backend_writer
// (CLICKHOUSE_WRITER_USERNAME), granted SELECT, INSERT, CREATE TABLE, ALTER DELETE and CREATE
// DATABASE ON pulse_imported.* (the database is created by the first pass, idempotently). Every
// statement is clamped by chdeadline.Within to the writer profile's max_execution_time ceiling.
// Reads of the copy run as the dashboard user (pulse_dashboard: SELECT ON pulse_imported.*), from
// internal/analytics/chdash.
package chimport

import (
	"fmt"
	"strings"

	"github.com/ciphera/pulse-backend/internal/database"
)

// Database is the mirror's ClickHouse database (this package's comment on why it is not `pulse`).
const Database = "pulse_imported"

// GenerationsTable is the marker table: one row version per (import_id, gen) state change.
const GenerationsTable = "generations"

// chType is a registry column's ClickHouse type.
func chType(kind database.ImportedMirrorKind) string {
	switch kind {
	case database.MirrorDate:
		return "Date32"
	case database.MirrorText:
		return "String"
	case database.MirrorTextLowCard:
		return "LowCardinality(String)"
	case database.MirrorNullText:
		return "Nullable(String)"
	case database.MirrorInt:
		return "Int64"
	case database.MirrorNullInt:
		return "Nullable(Int64)"
	case database.MirrorBool:
		return "Bool"
	}
	panic(fmt.Sprintf("chimport: unknown column kind %d", kind))
}

// orderByKeys is the sorting key after (import_id, gen): the longest prefix of the Postgres
// primary key (after import_id) that is copied, at most two columns. Every read filters
// import_id, gen and a date range (dimensions: and a dimension first), so this is what prunes.
func orderByKeys(t database.ImportedMirrorTable) []string {
	copied := map[string]bool{}
	for _, c := range t.Columns {
		copied[c.Name] = true
	}
	var out []string
	for _, k := range t.Key {
		if !copied[k.Name] || len(out) == 2 {
			break
		}
		out = append(out, k.Name)
	}
	return out
}

// TableDDL is one data table's CREATE statement, generated from the registry.
//
// PARTITION BY gen: a generation is the unit every write and every delete works on — it is
// inserted once, read whole, and retired whole — so the garbage collector removes one with
// `ALTER TABLE … DROP PARTITION {gen:UUID}`, a metadata operation, never a mutation that rewrites
// parts. The writer's ALTER DELETE grant covers DROP PARTITION (the same privilege on 25.8.33.6,
// as for pulse_daystate's ds_*). The partition count is the number of live generations — one per
// importing site, plus a re-copy in flight — far below anything that strains the server.
//
// Plain MergeTree: a generation is immutable, so there is no newer row version to replace and no
// FINAL on any read.
func TableDDL(t database.ImportedMirrorTable) string {
	cols := []string{"import_id UUID", "site_id UUID", "gen UUID"}
	for _, c := range t.Columns {
		cols = append(cols, c.Name+" "+chType(c.Kind))
	}
	order := append([]string{"import_id", "gen"}, orderByKeys(t)...)
	return fmt.Sprintf("CREATE TABLE IF NOT EXISTS %s.%s\n(\n    %s\n)\nENGINE = MergeTree\nPARTITION BY gen\nORDER BY (%s)",
		Database, t.Name, strings.Join(cols, ",\n    "), strings.Join(order, ", "))
}

// generationsDDL is the marker table. ReplacingMergeTree(updated_at, deleted): each state change
// (copying → ready → retired, a drift check's checked_at) inserts a new row version, the newest
// wins under FINAL, and a collected generation is a `deleted = 1` version, so the garbage collector
// needs no mutation here either. `stamp` is the copy's database.ImportedMirrorStamp: per table, its
// row count, each count column's sum and the content hash the drift check compares.
const generationsDDL = `CREATE TABLE IF NOT EXISTS pulse_imported.generations
(
    import_id   UUID,
    site_id     UUID,
    through     Date32,
    version     Int64,
    gen         UUID,
    state       Enum8('copying' = 1, 'ready' = 2, 'retired' = 3),
    rows        UInt64,
    stamp       Map(String, Int64),
    copied_at   DateTime64(6, 'UTC'),
    checked_at  DateTime64(6, 'UTC'),
    updated_at  DateTime64(6, 'UTC'),
    deleted     UInt8
)
ENGINE = ReplacingMergeTree(updated_at, deleted)
ORDER BY (import_id, gen)`

// Schema returns every statement ApplySchema runs, in order: the database, the five data tables,
// then the marker table. Every one is IF NOT EXISTS, safe on every pass of every replica.
func Schema() []string {
	out := make([]string, 0, len(database.ImportedMirrorTables)+2)
	out = append(out, "CREATE DATABASE IF NOT EXISTS "+Database)
	for _, t := range database.ImportedMirrorTables {
		out = append(out, TableDDL(t))
	}
	return append(out, generationsDDL)
}

// insertSQL is one data table's INSERT column list, in the registry's order.
func insertSQL(t database.ImportedMirrorTable) string {
	cols := []string{"import_id", "site_id", "gen"}
	for _, c := range t.Columns {
		cols = append(cols, c.Name)
	}
	return fmt.Sprintf("INSERT INTO %s.%s (%s)", Database, t.Name, strings.Join(cols, ", "))
}

// stampSQL is the ClickHouse side of a copy's check: one generation's row count and each count
// column's sum, in database.ImportedMirrorStamp's key order. The content hash is Go's alone (the
// drift check recomputes it from Postgres); ClickHouse proves the rows arrived, whole.
func stampSQL(t database.ImportedMirrorTable) (string, []string) {
	exprs := []string{"toInt64(count())"}
	keys := []string{t.Name + ".rows"}
	for _, c := range t.Columns {
		if c.Count {
			// * ifNull: sum() of a Nullable column over no rows (or only NULLs) is NULL, and an
			// * empty table must stamp 0, as the Go side does.
			exprs = append(exprs, fmt.Sprintf("toInt64(ifNull(sum(%s), 0))", c.Name))
			keys = append(keys, t.Name+"."+c.Name)
		}
	}
	return fmt.Sprintf("SELECT %s FROM %s.%s WHERE import_id = {import_id:UUID} AND gen = {gen:UUID}",
		strings.Join(exprs, ", "), Database, t.Name), keys
}
