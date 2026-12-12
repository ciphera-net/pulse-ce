// Package daystate is the exact per-day dashboard state for ClickHouse (PULSE-260 ↔ pulse-backend#966).
//
// Design: an internal note (§2 day-decomposability,
// §4.1 architecture, §4.2 the LSN invalidation rule, §4.3 timezone changes, §4.4 definition
// changes, §4.9 phases) and an internal note §4.3 (the
// Q2 merge-of-per-day-raw-answers oracle for crossing sessions).
//
// This package owns the STATE TABLES and THE PER-DAY BUILD: the DDL (schema.sql), the build that
// turns one (site, site-local day)'s raw `pulse.events` rows into additive counters plus
// uniqExactState visitor sets, and the merge-side SQL a read path runs over N built days to
// answer a multi-day card without re-sessionising a single raw row. It does NOT own: writing
// ds_dirty markers (pulse-cdc's flush path, a different lane), the builder daemon/scheduler that
// decides WHICH (site, day) is stale and in what order (§4.1 "Scheduling"), the ClickHouse user
// `pulse_daystate` or the `cmd/pulse-daystate` binary that wires this package into a process, and
// the dashboard read-path's eligibility/shadow-comparison logic (chdash, dashboard_engine*.go) —
// those are separate, explicitly out of this package's scope.
//
// Package layout:
//   - schema.go / schema.sql: the DDL, applied idempotently like internal/cdc's own schema.
//   - tables.go: tiers, generation ids, the definition hash (§4.4).
//   - build_sql.go: the day-scoped setup-stage SQL (ev/marks/visits/nu/dim_out, Q2-split) and the
//     per-table INSERT ... SELECT statements that populate ds_total/ds_bucket/ds_dim/ds_path/
//     ds_campaign/ds_goal/ds_meta for one chunk of (site, day)s.
//   - chunk.go: small-site chunking — grouping several cheap days under one row budget.
//   - build.go: Builder.Build, the orchestration that runs the above in order on one connection.
//   - merge.go: the per-card-group merge SQL a read path runs over N already-built days.
package daystate

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"regexp"
	"strings"
)

//go:embed schema.sql
var schemaSQL string

// ApplySchema runs schema.sql's statements, in order, against db — every statement is
// `CREATE ... IF NOT EXISTS`, so this is safe to call on every builder process start regardless
// of whether the schema already exists, the same contract internal/cdc.ClickHouse.ApplySchema
// carries for the mirror table itself. db must already be scoped to the target database (the
// shared `pulse` database both the mirror and this state live in) — this function issues no
// `CREATE DATABASE` of its own, mirroring internal/cdc/clickhouse.go's own division of labour
// (ensureDatabase is a one-time bootstrap concern, not this package's).
func ApplySchema(ctx context.Context, db *sql.DB) error {
	for _, stmt := range splitSQLStatements(schemaSQL) {
		if stmt == "" {
			continue
		}
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("daystate: apply schema statement %q: %w", firstLine(stmt), err)
		}
	}
	return nil
}

// Schema returns the embedded DDL text — exposed so DefHash (tables.go) can fold the state
// tables' own shape into the definition hash: a column added here is exactly as much a "the
// stored state no longer matches what the builder/reader expect" event as a changed SQL string,
// and §4.4 wants every such change to invalidate automatically.
func Schema() string { return schemaSQL }

// splitSQLStatements/firstLine: deliberately a second, small copy of internal/cdc/clickhouse.go's
// own helpers of the same name, not an import of that package. internal/cdc already depends on
// nothing in internal/analytics, and daystate must not create the reverse edge just to share four
// lines of comment-stripping — the two packages' schema files have no shared lifecycle (this one
// is additive-only DDL for different tables, never touched by the mirror's own migration path).
func splitSQLStatements(sqlText string) []string {
	var stripped strings.Builder
	for _, line := range strings.Split(sqlText, "\n") {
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

// identifierRe guards a ClickHouse table-name component before it is interpolated into generated
// SQL text (tier-suffixed table names, built from a fixed internal set — never request input —
// but checked anyway, the same discipline internal/cdc/clickhouse.go applies to CLICKHOUSE_DATABASE).
var identifierRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
