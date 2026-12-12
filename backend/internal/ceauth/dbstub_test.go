//go:build community

package ceauth

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// noRowsConnector is a database in which every query finds nothing: enough to show what a handler does with a token
// that no row holds, and to count the queries it asks.
type noRowsConnector struct{ queries *atomic.Int32 }

func (c noRowsConnector) Connect(context.Context) (driver.Conn, error) { return noRowsConn(c), nil }
func (noRowsConnector) Driver() driver.Driver                          { return nil }

type noRowsConn struct{ queries *atomic.Int32 }

func (noRowsConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("no prepared statements")
}
func (noRowsConn) Close() error              { return nil }
func (noRowsConn) Begin() (driver.Tx, error) { return nil, errors.New("no transactions") }
func (c noRowsConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	c.queries.Add(1)
	return noRows{}, nil
}

type noRows struct{}

func (noRows) Columns() []string         { return []string{"x"} }
func (noRows) Close() error              { return nil }
func (noRows) Next([]driver.Value) error { return io.EOF }

// fakeAccounts is a database that holds the accounts given (id → its userColumns row) and records every statement it
// is asked, with its arguments: enough to take a request through the accounts' code without Postgres. Every write
// affects one row, and the email change's update of the sessions (RETURNING id) answers endedSessions.
type fakeAccounts struct {
	mu            sync.Mutex
	users         map[string][]driver.Value
	endedSessions []string
	calls         []fakeCall
}

// fakeCall is one statement the database was asked, with its arguments.
type fakeCall struct {
	query string
	args  []driver.Value
}

// fakeUser is an account's row as userColumns reads it.
func fakeUser(id, email string, admin bool) []driver.Value {
	return []driver.Value{id, email, "A person", nil, admin, "seed", nil, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		false, true, true, true}
}

// called answers the statements asked so far whose text holds fragment.
func (f *fakeAccounts) called(fragment string) []fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeCall
	for _, c := range f.calls {
		if strings.Contains(c.query, fragment) {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeAccounts) Connect(context.Context) (driver.Conn, error) { return fakeAccountsConn{f}, nil }
func (f *fakeAccounts) Driver() driver.Driver                        { return nil }

type fakeAccountsConn struct{ f *fakeAccounts }

func (fakeAccountsConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("no prepared statements")
}
func (fakeAccountsConn) Close() error              { return nil }
func (fakeAccountsConn) Begin() (driver.Tx, error) { return fakeTx{}, nil }
func (fakeAccountsConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return fakeTx{}, nil
}

func (c fakeAccountsConn) record(query string, args []driver.NamedValue) []driver.Value {
	vals := make([]driver.Value, len(args))
	for i, a := range args {
		vals[i] = a.Value
	}
	c.f.mu.Lock()
	c.f.calls = append(c.f.calls, fakeCall{query: query, args: vals})
	c.f.mu.Unlock()
	return vals
}

func (c fakeAccountsConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	vals := c.record(query, args)
	switch {
	case strings.Contains(query, "FROM users WHERE id = $1") && len(vals) == 1:
		if id, ok := vals[0].(string); ok {
			if row, found := c.f.users[id]; found {
				return &fakeRows{cols: make([]string, len(row)), rows: [][]driver.Value{row}}, nil
			}
		}
	case strings.Contains(query, "UPDATE user_sessions") && strings.Contains(query, "RETURNING id"):
		rows := make([][]driver.Value, len(c.f.endedSessions))
		for i, sid := range c.f.endedSessions {
			rows[i] = []driver.Value{sid}
		}
		return &fakeRows{cols: []string{"id"}, rows: rows}, nil
	}
	return noRows{}, nil
}

func (c fakeAccountsConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.record(query, args)
	return driver.RowsAffected(1), nil
}

type fakeTx struct{}

func (fakeTx) Commit() error   { return nil }
func (fakeTx) Rollback() error { return nil }

// fakeRows answers the rows given.
type fakeRows struct {
	cols []string
	rows [][]driver.Value
	i    int
}

func (r *fakeRows) Columns() []string { return r.cols }
func (r *fakeRows) Close() error      { return nil }
func (r *fakeRows) Next(dest []driver.Value) error {
	if r.i >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.i])
	r.i++
	return nil
}
