package database

import (
	"database/sql"
	"log/slog"
	"time"

	"github.com/XSAM/otelsql"
)

// The rollup writer's own connection pool (PULSE-182 / INFRA-110, 02-10-2026).
//
// WHY A SEPARATE POOL. A Postgres backend keeps most of the memory its largest statement used
// until its connection closes: glibc does not hand freed memory back to the OS. Measured on the
// production primary at 00:26 UTC: a pulse backend with 93 MiB of private memory held 12.5 MiB of
// live allocations (8 MiB of it temp-table buffers, which only the rollup writer uses); the
// other ~80 MiB was freed but kept. The writer used to take its transactions from the shared
// pool, so every pooled connection that ever ran one write kept that peak for up to 30 minutes
// (ConnMaxLifetime), and 16 such connections held 475 MiB beside 512 MB of shared buffers in a
// 2 GiB container. The primary had been OOM-killed that way at 23:41 UTC on 01-10.
//
// With its own pool, writer-sized memory lives in at most WriterPoolMaxOpen backends, and those
// backends exit within writerPoolMaxLifetime (or writerPoolMaxIdle when the writer is quiet), so
// the memory goes back to the OS instead of accumulating across the shared pool.
//
// WriterPoolMaxOpen matches aggregator.rollupMaxConcurrentWriters (a test there pins it), so a
// writer never waits for a connection its own semaphore already allowed it to use. Only the replica
// holding the rollup lock writes, so the pool on the other replica stays empty.
const (
	WriterPoolMaxOpen     = 2
	writerPoolMaxLifetime = 2 * time.Minute
	writerPoolMaxIdle     = 30 * time.Second
)

// openWriterPool opens the writer's pool against the same database URL as the primary. It sets no
// statement_timeout: every writer transaction sets its own bounds LOCAL (aggregator
// setWriterMemoryBounds and its statement/lock timeouts).
func openWriterPool(databaseURL string) (*sql.DB, error) {
	db, err := otelsql.Open("postgres", databaseURL, otelsqlOptions()...)
	if err != nil {
		return nil, err
	}
	configureWriterPool(db)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func configureWriterPool(db *sql.DB) {
	db.SetMaxOpenConns(WriterPoolMaxOpen)
	db.SetMaxIdleConns(WriterPoolMaxOpen)
	db.SetConnMaxLifetime(writerPoolMaxLifetime)
	db.SetConnMaxIdleTime(writerPoolMaxIdle)
}

// WriterDB is the pool the rollup writer begins its transactions on: the writer's own pool when it
// is open, otherwise the primary pool (tests built with NewClientFromDB, or a writer pool that
// failed to open, which is logged at ERROR where it happens).
func (c *Client) WriterDB() *sql.DB {
	if w := c.writerPtr.Load(); w != nil {
		return w
	}
	return c.primaryDB()
}

// SetWriterPool installs db as the writer's pool (nil reverts to the primary), closing the pool it
// replaces after the same grace period Reconnect gives the primary. Used at boot, on credential
// rotation, and by tests.
func (c *Client) SetWriterPool(db *sql.DB) {
	old := c.writerPtr.Swap(db)
	if old != nil && old != db {
		go func() {
			time.Sleep(10 * time.Second)
			old.Close()
		}()
	}
}

// reopenWriterPool replaces the writer's pool with one on databaseURL. On failure it falls back to
// the primary pool rather than keep a pool whose credentials are about to expire.
func (c *Client) reopenWriterPool(databaseURL string) {
	db, err := openWriterPool(databaseURL)
	if err != nil {
		slog.Error("rollup writer pool failed to open; the writer uses the primary pool until the next rotation",
			"error", err)
		c.SetWriterPool(nil)
		return
	}
	c.SetWriterPool(db)
	c.applyDrain(db) // after the swap, as in Reconnect
}
