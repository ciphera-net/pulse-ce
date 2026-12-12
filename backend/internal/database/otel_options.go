package database

import (
	"github.com/XSAM/otelsql"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
)

// otelsqlOptions is the single place every otelsql.Open call in this package draws its
// instrumentation options from (NewClient, openPool and openWriterPool — INFRA-77). Centralised
// so the span cut below can't drift between the three call sites the way the shared
// semconv.DBSystemPostgreSQL/DBNamespace attributes already didn't: those were duplicated three
// times with no helper, and the SpanOptions here only needed to go in once.
//
// All three omissions suppress a SPAN, never the underlying behaviour: the connection is still
// reset, the prepared statement is still prepared, the rows are still read — see
// vendor/github.com/XSAM/otelsql/conn.go (ResetSession, PrepareContext) and rows.go (newRows),
// where the Omit* check only gates `createSpan`, never the call into the wrapped driver.
//
//   - OmitConnResetSession: database/sql calls ResetSession on EVERY pooled-connection reuse
//     (verified against GOROOT database/sql/sql.go, conn()), so this is pure pool bookkeeping on
//     the hottest possible path — measured at 78.9 spans/s, the single largest span source in
//     the OOM, and it carries no information this service's dashboards or alerts read.
//   - OmitRows: one sql.rows span per query lifetime, ended at Close — measured at 32.2/s,
//     matching sql.conn.query 1:1. The query's own sql.conn.exec/query span already carries the
//     statement and its outcome; the Rows span adds only "how long the caller took to iterate".
//   - OmitConnPrepare: this codebase DOES use PrepareContext — internal/eventbuffer/buffer.go
//     (every 1s batch flush), internal/database/ingest_drops.go, internal/pagerules/reprocess.go,
//     cmd/renormalize-legacy-paths/main.go — so the design's "if prepares appear" condition is
//     met. lib/pq's conn implements the non-context driver.Execer/driver.Queryer directly
//     (vendor/github.com/lib/pq/conn.go), so ordinary Exec/Query calls never go through Prepare
//     at all; this only ever fires for the explicit PrepareContext call sites above.
//
// Left IN, deliberately: sql.conn.exec, sql.conn.query, sql.conn.begin_tx, sql.tx.commit/
// rollback. Each of those is a real unit of work — a statement actually ran, a transaction
// actually opened or closed — and SpanOptions has no Omit field for exec/query/begin_tx/commit
// in the first place (vendor/github.com/XSAM/otelsql/config.go SpanOptions struct): they are not
// bookkeeping the way reset_session/rows/prepare are, so there was nothing offered to omit and
// nothing here chose to keep by accident.
func otelsqlOptions() []otelsql.Option {
	return []otelsql.Option{
		otelsql.WithAttributes(
			semconv.DBSystemPostgreSQL,
			semconv.DBNamespace("pulse"),
		),
		otelsql.WithSpanOptions(otelsql.SpanOptions{
			OmitConnResetSession: true,
			OmitRows:             true,
			OmitConnPrepare:      true,
		}),
	}
}
