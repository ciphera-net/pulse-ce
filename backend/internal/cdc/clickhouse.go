package cdc

import (
	"context"
	_ "embed"
	"fmt"
	"regexp"
	"strings"

	"github.com/ClickHouse/clickhouse-go/v2"
	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

//go:embed schema.sql
var schemaSQL string

// Config is the ClickHouse connection a schema apply or a fixture writer uses.
type Config struct {
	ClickHouseAddr     string
	ClickHouseUser     string
	ClickHousePassword string
	ClickHouseDatabase string
}

// ClickHouse wraps the native-protocol connection.
type ClickHouse struct {
	conn chdriver.Conn
}

// chIdentifierRe guards CLICKHOUSE_DATABASE before it is interpolated into a
// CREATE DATABASE statement — a database name is not a bindable query
// parameter in the native protocol's DDL path, so this is the one place a
// configured value reaches raw SQL text.
var chIdentifierRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ensureDatabase creates cfg.ClickHouseDatabase if it does not already exist,
// over a short-lived bootstrap connection scoped to "default" (which always
// exists) — the real connection ConnectClickHouse returns is scoped to the
// target database from the start, so every later unqualified table reference
// (schema.sql, and every query in this package) resolves there with no
// per-query database-qualification needed anywhere else.
func ensureDatabase(ctx context.Context, cfg *Config) error {
	if !chIdentifierRe.MatchString(cfg.ClickHouseDatabase) {
		return fmt.Errorf("CLICKHOUSE_DATABASE %q is not a plain identifier", cfg.ClickHouseDatabase)
	}
	bootstrap, err := clickhouse.Open(&clickhouse.Options{
		Addr: strings.Split(cfg.ClickHouseAddr, ","),
		Auth: clickhouse.Auth{
			Database: "default",
			Username: cfg.ClickHouseUser,
			Password: cfg.ClickHousePassword,
		},
	})
	if err != nil {
		return fmt.Errorf("open bootstrap clickhouse connection: %w", err)
	}
	defer bootstrap.Close()
	if err := bootstrap.Exec(ctx, "CREATE DATABASE IF NOT EXISTS "+cfg.ClickHouseDatabase); err != nil {
		return fmt.Errorf("create database %s: %w", cfg.ClickHouseDatabase, err)
	}
	return nil
}

// ConnectClickHouse ensures CLICKHOUSE_DATABASE exists, then opens the
// native-protocol connection the pipeline uses for everything else, scoped to
// that database. Options.Addr takes a comma-separated host:port list for
// parity with how every other address in this codebase is configured; most
// deployments give exactly one.
func ConnectClickHouse(ctx context.Context, cfg *Config) (*ClickHouse, error) {
	if err := ensureDatabase(ctx, cfg); err != nil {
		return nil, err
	}
	conn, err := clickhouse.Open(&clickhouse.Options{
		Addr: strings.Split(cfg.ClickHouseAddr, ","),
		Auth: clickhouse.Auth{
			Database: cfg.ClickHouseDatabase,
			Username: cfg.ClickHouseUser,
			Password: cfg.ClickHousePassword,
		},
		// 🔴 use_query_condition_cache is OFF on this connection. Measured on
		// production (03-10-2026, ClickHouse 25.8.33.6): the cache is keyed on
		// the query's literal text, and clickhouse-go's native-protocol driver
		// substitutes every `?` client-side before the query reaches the
		// server — so CurrentRow's WHERE id = ? AND timestamp = ? sends a
		// UNIQUE query string per row, which can only ever miss on lookup and
		// burn one fresh entry on write. Over 5.6h this grew to 2,804,379
		// entries; the cache's own accounting (QueryConditionCacheBytes)
		// reports ~32B/entry against the 106,700,800-byte default cap, but
		// jemalloc's actual bin growth is ~450B/entry (the 8/96/128/192B bins
		// each grow by ~one allocation per entry), so the byte cap in practice
		// admits ~3.3M entries — about 1.4GiB of real memory the accounting
		// does not see. SYSTEM DROP QUERY CONDITION CACHE at 21:30:13 UTC
		// freed entries 2,804,379 -> 991 and jemalloc.allocated 1.77GiB ->
		// 673MiB. A cache that cannot be hit by construction has no upside to
		// pay this for. Settings here is connection-level (Options.Settings),
		// not a per-query override — clickhouse-go's sendQuery merges it into
		// every query's Settings block via connect.settings(), so it reaches
		// Query, Exec and Batch alike without touching call sites. The
		// short-lived bootstrap connection in ensureDatabase does not need
		// it: it runs one CREATE DATABASE and nothing it executes is a SELECT
		// this cache could ever populate.
		Settings: clickhouse.Settings{
			"use_query_condition_cache": 0,
		},
		// The pipeline is a single writer applying one batch at a time, plus
		// a lookup on every DecodeUpdate/DecodeDelete call whose (id,
		// timestamp) is not already resolved within the unflushed batch
		// (Decoder.lookup checks the batch-local cache first and only reaches
		// CurrentRow on a miss there) — a handful of connections is plenty
		// and keeps this a well-behaved neighbour of whatever else lands on
		// this ClickHouse node.
		MaxOpenConns: 8,
		MaxIdleConns: 4,
	})
	if err != nil {
		return nil, fmt.Errorf("open clickhouse: %w", err)
	}
	if err := conn.Ping(ctx); err != nil {
		return nil, fmt.Errorf("ping clickhouse: %w", err)
	}
	return &ClickHouse{conn: conn}, nil
}

func (ch *ClickHouse) Close() error { return ch.conn.Close() }

func (ch *ClickHouse) Ping(ctx context.Context) error { return ch.conn.Ping(ctx) }

// ApplySchema runs schema.sql's statements, in order, against the connection.
// Every statement is CREATE ... IF NOT EXISTS, so this is safe to call on
// every process start regardless of whether the database already has the
// schema — the one-time-setup / every-start distinction that matters for a
// migration does not apply here, because there is nothing to migrate: this
// schema has had no prior version.
func (ch *ClickHouse) ApplySchema(ctx context.Context) error {
	for _, stmt := range splitSQLStatements(schemaSQL) {
		if stmt == "" {
			continue
		}
		if err := ch.conn.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("apply schema statement %q: %w", firstLine(stmt), err)
		}
	}
	return nil
}

// splitSQLStatements strips `--` line comments, then splits what remains on
// top-level semicolons. Comments are stripped FIRST, deliberately: a prose
// comment is free to use a semicolon mid-sentence, and splitting before stripping would cut a statement in two
// at a semicolon that was never SQL — producing a comment-only fragment
// ClickHouse rejects as an empty query, and silently separating that
// statement's real DDL from the CREATE TABLE it belongs to. schema.sql has no
// string literal containing a semicolon and no stored procedure body, so this
// is exact for this file — a general SQL splitter would be the wrong amount
// of machinery for one hand-written, hand-reviewed DDL file.
func splitSQLStatements(sql string) []string {
	var stripped strings.Builder
	for _, line := range strings.Split(sql, "\n") {
		if i := strings.Index(line, "--"); i >= 0 {
			line = line[:i]
		}
		stripped.WriteString(line)
		stripped.WriteByte('\n')
	}

	parts := strings.Split(stripped.String(), ";")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// --- batch writer ------------------------------------------------------------

// insertColumnNames is every ClickHouse column in table order, including the
// two bookkeeping columns, used to build the Writer's INSERT statement once.
var insertColumnNames = ColumnNames("_version", "_deleted")

// Writer applies rows to ClickHouse as one PrepareBatch per Flush: the shape pulse-cdc wrote pulse.events
// in, kept for the tests that load Postgres-shaped fixtures into it (the pre-cut way).
type Writer struct {
	ch *ClickHouse
}

func NewWriter(ch *ClickHouse) *Writer { return &Writer{ch: ch} }

// Row is one fully-resolved row, ready to append: every value already converted to what the ClickHouse
// driver expects for its column (see columns.go's Parse functions), in Columns order.
type Row struct {
	Values  []any // len(Columns), in Columns order
	Version uint64
	Deleted uint8
	// Op is a label for the caller ("insert", "update", "delete"); never written to ClickHouse.
	Op string
}

// Flush sends rows as one batch. An empty slice is a no-op (no round trip).
func (w *Writer) Flush(ctx context.Context, rows []Row) error {
	if len(rows) == 0 {
		return nil
	}
	batch, err := w.ch.conn.PrepareBatch(ctx, "INSERT INTO events ("+strings.Join(insertColumnNames, ", ")+")")
	if err != nil {
		return fmt.Errorf("prepare batch: %w", err)
	}
	defer batch.Close()

	for _, r := range rows {
		args := make([]any, 0, len(r.Values)+2)
		args = append(args, r.Values...)
		args = append(args, r.Version, r.Deleted)
		if err := batch.Append(args...); err != nil {
			return fmt.Errorf("append row (id=%v): %w", firstOrNil(r.Values), err)
		}
	}
	return batch.Send()
}

func firstOrNil(v []any) any {
	if len(v) == 0 {
		return nil
	}
	return v[0]
}
