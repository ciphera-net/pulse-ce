package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/lib/pq"
)

// pgRecorder is every statement a Postgres pool ran, and every error the server sent back for one,
// whatever the caller did with it afterwards: a worker that logs and carries on, or one that
// swallows the error, is caught here all the same.
type pgRecorder struct {
	mu    sync.Mutex
	stmts []string
	errs  []pgRecordedError
}

type pgRecordedError struct {
	stmt, code, msg string
}

func (r *pgRecorder) stmt(q string) {
	r.mu.Lock()
	r.stmts = append(r.stmts, q)
	r.mu.Unlock()
}

func (r *pgRecorder) err(q string, err error) {
	if err == nil {
		return
	}
	var pe *pq.Error
	code, msg := "", err.Error()
	if errors.As(err, &pe) {
		code, msg = string(pe.Code), pe.Message
	}
	r.mu.Lock()
	r.errs = append(r.errs, pgRecordedError{stmt: q, code: code, msg: msg})
	r.mu.Unlock()
}

// mark is where a step starts: touches(mark) is what it did.
func (r *pgRecorder) mark() (stmts, errs int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.stmts), len(r.errs)
}

// touchesPostgresEventsSQL is any reference to the table, its partitions or the two partition
// functions dropped with it, in statement text: `FROM`/`JOIN`/`UPDATE`/`INTO`/`TABLE events`, a
// partition name, a catalogue lookup by name ('events'::regclass, relname = 'events'), a function
// call. quarantined_events, event_deletions, pulse.events and ingest_* never match.
var touchesPostgresEventsSQL = regexp.MustCompile(`(?i)(\b(FROM|JOIN|UPDATE|INTO|TABLE)\s+(ONLY\s+)?(public\.)?events\b|\bevents_y\d|'events'\s*::\s*regclass|relname\s*(=|LIKE|IN)\s*\(?\s*'events|\bcreate_monthly_partition\s*\(|\bdrop_expired_partitions\s*\()`)

// touches is every statement since mark that references Postgres `events`, and every error since mark
// that says a relation or function is missing — in a fully migrated database whose only missing
// objects are `events`, its partitions and its two functions, those are exactly the accesses.
func (r *pgRecorder) touches(stmts0, errs0 int) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, q := range r.stmts[stmts0:] {
		if touchesPostgresEventsSQL.MatchString(q) {
			out = append(out, "statement: "+oneLine(q))
		}
	}
	for _, e := range r.errs[errs0:] {
		if e.code == "42P01" || e.code == "42883" || strings.Contains(e.msg, `"events"`) || strings.Contains(e.msg, "events_y") {
			out = append(out, fmt.Sprintf("error %s %s: %s", e.code, e.msg, oneLine(e.stmt)))
		}
	}
	return out
}

func oneLine(q string) string {
	q = strings.Join(strings.Fields(q), " ")
	if len(q) > 400 {
		q = q[:400] + " …"
	}
	return q
}

// assertNoTouch fails t with every touch since the mark.
func (r *pgRecorder) assertNoTouch(t *testing.T, what string, stmts0, errs0 int) {
	t.Helper()
	if got := r.touches(stmts0, errs0); len(got) > 0 {
		t.Errorf("%s touched Postgres `events` (dropped in this database, as it will be in production):\n  %s", what, strings.Join(got, "\n  "))
	}
}

// openRecordedPostgres opens dsn through lib/pq with every statement and every error recorded.
func openRecordedPostgres(t *testing.T, dsn string) (*sql.DB, *pgRecorder) {
	t.Helper()
	inner, err := pq.NewConnector(dsn)
	if err != nil {
		t.Fatal(err)
	}
	rec := &pgRecorder{}
	db := sql.OpenDB(recConnector{inner: inner, rec: rec})
	t.Cleanup(func() { _ = db.Close() })
	return db, rec
}

type recConnector struct {
	inner driver.Connector
	rec   *pgRecorder
}

func (c recConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.inner.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &recConn{inner: conn, rec: c.rec}, nil
}

func (c recConnector) Driver() driver.Driver { return c.inner.Driver() }

type recConn struct {
	inner driver.Conn
	rec   *pgRecorder
}

func (c *recConn) Prepare(q string) (driver.Stmt, error) {
	c.rec.stmt(q)
	st, err := c.inner.Prepare(q)
	c.rec.err(q, err)
	if err != nil {
		return nil, err
	}
	return &recStmt{inner: st, q: q, rec: c.rec}, nil
}

func (c *recConn) PrepareContext(ctx context.Context, q string) (driver.Stmt, error) {
	pc, ok := c.inner.(driver.ConnPrepareContext)
	if !ok {
		return c.Prepare(q)
	}
	c.rec.stmt(q)
	st, err := pc.PrepareContext(ctx, q)
	c.rec.err(q, err)
	if err != nil {
		return nil, err
	}
	return &recStmt{inner: st, q: q, rec: c.rec}, nil
}

func (c *recConn) Close() error { return c.inner.Close() }

//nolint:staticcheck // driver.Conn's Begin is part of the interface being wrapped.
func (c *recConn) Begin() (driver.Tx, error) { return c.inner.Begin() } //nolint:staticcheck

func (c *recConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if b, ok := c.inner.(driver.ConnBeginTx); ok {
		return b.BeginTx(ctx, opts)
	}
	return c.inner.Begin() //nolint:staticcheck
}

func (c *recConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	e, ok := c.inner.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	c.rec.stmt(q)
	res, err := e.ExecContext(ctx, q, args)
	if !errors.Is(err, driver.ErrSkip) {
		c.rec.err(q, err)
	}
	return res, err
}

func (c *recConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	qc, ok := c.inner.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	c.rec.stmt(q)
	rows, err := qc.QueryContext(ctx, q, args)
	if !errors.Is(err, driver.ErrSkip) {
		c.rec.err(q, err)
	}
	return rows, err
}

func (c *recConn) Ping(ctx context.Context) error {
	if p, ok := c.inner.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c *recConn) ResetSession(ctx context.Context) error {
	if r, ok := c.inner.(driver.SessionResetter); ok {
		return r.ResetSession(ctx)
	}
	return nil
}

func (c *recConn) IsValid() bool {
	if v, ok := c.inner.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

type recStmt struct {
	inner driver.Stmt
	q     string
	rec   *pgRecorder
}

func (s *recStmt) Close() error  { return s.inner.Close() }
func (s *recStmt) NumInput() int { return s.inner.NumInput() }

//nolint:staticcheck // driver.Stmt's Exec/Query are part of the interface being wrapped.
func (s *recStmt) Exec(args []driver.Value) (driver.Result, error) {
	res, err := s.inner.Exec(args) //nolint:staticcheck
	s.rec.err(s.q, err)
	return res, err
}

//nolint:staticcheck
func (s *recStmt) Query(args []driver.Value) (driver.Rows, error) {
	rows, err := s.inner.Query(args) //nolint:staticcheck
	s.rec.err(s.q, err)
	return rows, err
}

func (s *recStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if e, ok := s.inner.(driver.StmtExecContext); ok {
		res, err := e.ExecContext(ctx, args)
		s.rec.err(s.q, err)
		return res, err
	}
	vals := make([]driver.Value, len(args))
	for i, a := range args {
		vals[i] = a.Value
	}
	return s.Exec(vals)
}

func (s *recStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if q, ok := s.inner.(driver.StmtQueryContext); ok {
		rows, err := q.QueryContext(ctx, args)
		s.rec.err(s.q, err)
		return rows, err
	}
	vals := make([]driver.Value, len(args))
	for i, a := range args {
		vals[i] = a.Value
	}
	return s.Query(vals)
}
