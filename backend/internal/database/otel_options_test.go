package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"io"
	"sync/atomic"
	"testing"

	"github.com/XSAM/otelsql"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// --- a minimal fake database/sql driver -------------------------------------------------
//
// otelsql wraps at the database/sql DRIVER level, so it needs no real database to exercise:
// a fake driver.Conn implementing exactly the interfaces otelsql instruments (ExecerContext,
// QueryerContext, ConnPrepareContext, SessionResetter) is enough to drive every code path this
// test cares about, deterministically and with no network. Modeled on lib/pq's own shape
// (vendor/github.com/lib/pq/conn.go): lib/pq implements the non-context Execer/Queryer
// directly, so plain Exec/Query never goes through Prepare — this fake reproduces that so the
// test's "no sql.conn.prepare for ordinary calls" expectation matches production.

type otelFakeDriver struct{}

func (otelFakeDriver) Open(name string) (driver.Conn, error) { return &otelFakeConn{}, nil }

type otelFakeConn struct{}

func (c *otelFakeConn) Prepare(query string) (driver.Stmt, error) { return &otelFakeStmt{}, nil }
func (c *otelFakeConn) Close() error                              { return nil }
func (c *otelFakeConn) Begin() (driver.Tx, error)                 { return otelFakeTx{}, nil } //nolint:staticcheck

func (c *otelFakeConn) ExecContext(_ context.Context, _ string, _ []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(1), nil
}

func (c *otelFakeConn) QueryContext(_ context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
	return &otelFakeRows{}, nil
}

func (c *otelFakeConn) PrepareContext(_ context.Context, _ string) (driver.Stmt, error) {
	return &otelFakeStmt{}, nil
}

// ResetSession makes otelFakeConn a driver.SessionResetter, same as lib/pq's *conn — this is what
// lets the test exercise otelsql's reset-session wrapping at all; without it otelsql has
// nothing to instrument there (vendor/github.com/XSAM/otelsql/conn.go ResetSession: "Driver
// does not implement, there is nothing to do").
func (c *otelFakeConn) ResetSession(_ context.Context) error { return nil }

var _ driver.Pinger = (*otelFakeConn)(nil)

func (c *otelFakeConn) Ping(_ context.Context) error { return nil }

type otelFakeRows struct{ n int }

func (r *otelFakeRows) Columns() []string { return []string{"x"} }
func (r *otelFakeRows) Close() error      { return nil }
func (r *otelFakeRows) Next(dest []driver.Value) error {
	if r.n >= 1 {
		return io.EOF
	}
	r.n++
	dest[0] = int64(1)
	return nil
}

type otelFakeStmt struct{}

func (s *otelFakeStmt) Close() error  { return nil }
func (s *otelFakeStmt) NumInput() int { return 0 }
func (s *otelFakeStmt) Exec(_ []driver.Value) (driver.Result, error) {
	return driver.RowsAffected(1), nil
}
func (s *otelFakeStmt) Query(_ []driver.Value) (driver.Rows, error) { return &otelFakeRows{}, nil }

type otelFakeTx struct{}

func (otelFakeTx) Commit() error   { return nil }
func (otelFakeTx) Rollback() error { return nil }

var otelFakeDriverSeq atomic.Int64

// registerFakeDriver registers a fresh otelFakeDriver under a unique name, so parallel/repeated
// test runs never collide on sql.Register's single global namespace.
func registerFakeDriver(t *testing.T) string {
	t.Helper()
	name := fmt.Sprintf("fake-otelsql-test-%d", otelFakeDriverSeq.Add(1))
	sql.Register(name, otelFakeDriver{})
	return name
}

// TestOtelsqlOptionsOmitBookkeepingSpans proves tracingOptions()^Wotelsqlgo's actual helper,
// otelsqlOptions(), suppresses exactly the three bookkeeping span kinds INFRA-77 measured as
// the OOM's dominant cost (sql.conn.reset_session, sql.rows, sql.conn.prepare) while leaving
// real work spans (sql.conn.exec, sql.conn.query) intact — i.e. it turns off bookkeeping
// spans, not tracing.
func TestOtelsqlOptionsOmitBookkeepingSpans(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))

	driverName := registerFakeDriver(t)

	opts := append([]otelsql.Option{otelsql.WithTracerProvider(tp)}, otelsqlOptions()...)
	db, err := otelsql.Open(driverName, "", opts...)
	if err != nil {
		t.Fatalf("otelsql.Open: %v", err)
	}
	defer db.Close()

	// A single connection, reused: this is what forces database/sql to call ResetSession on
	// the SECOND acquire (verified against GOROOT database/sql/sql.go, conn()) — a single
	// query would never exercise that path at all, and the omission would go untested.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	ctx := context.Background()

	if _, err := db.ExecContext(ctx, "fake exec 1"); err != nil {
		t.Fatalf("first ExecContext: %v", err)
	}

	rows, err := db.QueryContext(ctx, "fake query")
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			t.Fatalf("rows.Scan: %v", err)
		}
	}
	if err := rows.Close(); err != nil { // must Close to end the (possible) sql.rows span
		t.Fatalf("rows.Close: %v", err)
	}

	stmt, err := db.PrepareContext(ctx, "fake prepared")
	if err != nil {
		t.Fatalf("PrepareContext: %v", err)
	}
	if err := stmt.Close(); err != nil {
		t.Fatalf("stmt.Close: %v", err)
	}

	// Second acquire of the SAME (MaxOpenConns=1) connection — triggers ResetSession.
	if _, err := db.ExecContext(ctx, "fake exec 2"); err != nil {
		t.Fatalf("second ExecContext: %v", err)
	}

	names := map[string]int{}
	for _, s := range sr.Ended() {
		names[s.Name()]++
	}

	for _, forbidden := range []string{
		string(otelsql.MethodConnResetSession),
		string(otelsql.MethodRows),
		string(otelsql.MethodConnPrepare),
	} {
		if n := names[forbidden]; n > 0 {
			t.Errorf("otelsqlOptions() did not omit %q: got %d span(s); all ended spans: %v", forbidden, n, names)
		}
	}

	// Positive control: otelsqlOptions() must suppress ONLY the bookkeeping spans, never
	// tracing as a whole — real work must still be visible.
	if names[string(otelsql.MethodConnExec)] == 0 {
		t.Errorf("expected at least one %s span; otelsqlOptions() must not disable tracing entirely. got: %v",
			otelsql.MethodConnExec, names)
	}
	if names[string(otelsql.MethodConnQuery)] == 0 {
		t.Errorf("expected at least one %s span; otelsqlOptions() must not disable tracing entirely. got: %v",
			otelsql.MethodConnQuery, names)
	}
}
