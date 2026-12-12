package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync/atomic"
	"testing"
)

// drainConnector hands out connections that need no server, and counts how many are open.
type drainConnector struct{ open atomic.Int64 }

func (f *drainConnector) Connect(context.Context) (driver.Conn, error) {
	f.open.Add(1)
	return &drainConn{f: f}, nil
}
func (f *drainConnector) Driver() driver.Driver { return drainDriver{} }

type drainDriver struct{}

func (drainDriver) Open(string) (driver.Conn, error) { return nil, errors.New("use the connector") }

type drainConn struct{ f *drainConnector }

func (c *drainConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not supported") }
func (c *drainConn) Close() error                        { c.f.open.Add(-1); return nil }
func (c *drainConn) Begin() (driver.Tx, error)           { return nil, errors.New("not supported") }

// warmPool checks out n connections at once and returns them, leaving n idle in the pool.
func warmPool(t *testing.T, db *sql.DB, n int) {
	t.Helper()
	conns := make([]*sql.Conn, 0, n)
	for i := 0; i < n; i++ {
		c, err := db.Conn(context.Background())
		if err != nil {
			t.Fatalf("conn %d: %v", i, err)
		}
		conns = append(conns, c)
	}
	for _, c := range conns {
		_ = c.Close()
	}
}

func newDrainTestClient(t *testing.T) (*Client, *drainConnector, *sql.DB) {
	t.Helper()
	fc := &drainConnector{}
	db := sql.OpenDB(fc)
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(12)
	db.SetMaxIdleConns(12)
	c := &Client{}
	c.dbPtr.Store(db)
	return c, fc, db
}

func TestBeginDrainReleasesIdleConnections(t *testing.T) {
	c, fc, db := newDrainTestClient(t)
	warmPool(t, db, 5)
	if idle, open := db.Stats().Idle, fc.open.Load(); idle != 5 || open != 5 {
		t.Fatalf("before the drain: %d idle, %d open; want 5 and 5", idle, open)
	}

	c.BeginDrain()

	if idle, open := db.Stats().Idle, fc.open.Load(); idle != 0 || open != 0 {
		t.Fatalf("after the drain: %d idle, %d open; want 0 and 0", idle, open)
	}
	// A query during the drain still gets a connection, and gives it back to the server.
	warmPool(t, db, 2)
	if idle, open := db.Stats().Idle, fc.open.Load(); idle != 0 || open != 0 {
		t.Fatalf("a connection used during the drain stayed open: %d idle, %d open", idle, open)
	}
}

func TestBeginDrainReachesTheWriterPoolAndIsIdempotent(t *testing.T) {
	c, _, _ := newDrainTestClient(t)
	wc := &drainConnector{}
	writer := sql.OpenDB(wc)
	t.Cleanup(func() { _ = writer.Close() })
	writer.SetMaxIdleConns(WriterPoolMaxOpen)
	c.writerPtr.Store(writer)
	warmPool(t, writer, WriterPoolMaxOpen)

	c.BeginDrain()
	c.BeginDrain()

	if idle := writer.Stats().Idle; idle != 0 {
		t.Fatalf("writer pool after the drain: %d idle, want 0", idle)
	}
}

func TestApplyDrainOnlyAfterBeginDrain(t *testing.T) {
	c, _, _ := newDrainTestClient(t)
	fc := &drainConnector{}
	rotated := sql.OpenDB(fc) // stands in for a pool a credential rotation opens
	t.Cleanup(func() { _ = rotated.Close() })
	rotated.SetMaxIdleConns(12)

	c.applyDrain(rotated)
	warmPool(t, rotated, 3)
	if idle := rotated.Stats().Idle; idle != 3 {
		t.Fatalf("before any drain a new pool keeps its idle connections: %d idle, want 3", idle)
	}

	c.BeginDrain()
	c.applyDrain(rotated)
	if idle, open := rotated.Stats().Idle, fc.open.Load(); idle != 0 || open != 0 {
		t.Fatalf("a pool opened during the drain kept connections: %d idle, %d open", idle, open)
	}
}
